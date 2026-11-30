// mail-policy is what Postfix asks before it takes a message from a client
// that signed in: how many recipients that login has sent to in the last hour
// and the last day, and whether this message stays within both limits.
//
// It speaks Postfix's policy delegation protocol (SMTPD_POLICY_README) on
// one TCP port and is asked at the DATA stage, where Postfix knows how many
// recipients it accepted for the message. A message from a client that did
// not sign in is none of its business and gets "dunno".
//
// The counts are kept in memory: a restart forgets them. Limits are per
// login; LIMITS_FILE names a file that gives single logins limits of their
// own, read again whenever it changes.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Limit is how many recipients a login may send to in an hour and in a day.
// Zero means no limit for that window.
type Limit struct {
	Hour, Day int
}

// sent is a number of recipients accepted at a time.
type sent struct {
	at time.Time
	n  int
}

// Counter holds what each login sent in the last day.
type Counter struct {
	mu     sync.Mutex
	logins map[string][]sent
	now    func() time.Time
}

// NewCounter returns an empty Counter that reads the time from now.
func NewCounter(now func() time.Time) *Counter {
	return &Counter{logins: map[string][]sent{}, now: now}
}

// Take counts n recipients for login when that stays within limit, and says
// whether it did. A message that would pass a limit is not counted: what was
// refused was not sent.
func (c *Counter) Take(login string, n int, limit Limit) (ok bool, hour, day int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	kept := c.logins[login][:0]
	for _, s := range c.logins[login] {
		if now.Sub(s.at) < 24*time.Hour {
			kept = append(kept, s)
			day += s.n
			if now.Sub(s.at) < time.Hour {
				hour += s.n
			}
		}
	}
	ok = (limit.Hour == 0 || hour+n <= limit.Hour) && (limit.Day == 0 || day+n <= limit.Day)
	if ok {
		kept = append(kept, sent{now, n})
	}
	if len(kept) == 0 {
		delete(c.logins, login)
	} else {
		c.logins[login] = kept
	}
	return ok, hour, day
}

// Limits is the limit of every login: one default and the logins that have
// their own, from a file of "login hour day" lines.
type Limits struct {
	Default Limit
	path    string

	mu     sync.Mutex
	read   time.Time
	logins map[string]Limit
}

// For returns the limit of login. The file is read again when it changed; a
// file that cannot be read or holds a bad line keeps the limits read before,
// and says so in the log.
func (l *Limits) For(login string) Limit {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path != "" {
		if info, err := os.Stat(l.path); err == nil && !info.ModTime().Equal(l.read) {
			l.read = info.ModTime()
			if logins, err := readLimits(l.path); err != nil {
				log.Printf("limits: %s is kept as read before: %v", l.path, err)
			} else {
				l.logins = logins
				log.Printf("limits: %d logins have their own, the others %d an hour and %d a day",
					len(logins), l.Default.Hour, l.Default.Day)
			}
		}
	}
	if own, ok := l.logins[login]; ok {
		return own
	}
	return l.Default
}

func readLimits(path string) (map[string]Limit, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the operator's own file
	if err != nil {
		return nil, err
	}
	out := map[string]Limit{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want \"login hour day\"", i+1)
		}
		hour, errH := strconv.Atoi(f[1])
		day, errD := strconv.Atoi(f[2])
		if errH != nil || errD != nil || hour < 0 || day < 0 {
			return nil, fmt.Errorf("line %d: hour and day are whole numbers, 0 for no limit", i+1)
		}
		out[strings.ToLower(f[0])] = Limit{hour, day}
	}
	return out, nil
}

// Policy answers Postfix's requests.
type Policy struct {
	Counter *Counter
	Limits  *Limits
}

// Decide returns the action for one request, given as its attributes.
func (p *Policy) Decide(attrs map[string]string) string {
	login := strings.ToLower(attrs["sasl_username"])
	if login == "" || attrs["protocol_state"] != "DATA" {
		return "dunno"
	}
	n, _ := strconv.Atoi(attrs["recipient_count"])
	if n < 1 {
		n = 1
	}
	limit := p.Limits.For(login)
	ok, hour, day := p.Counter.Take(login, n, limit)
	if ok {
		return "dunno"
	}
	log.Printf("refused: login=%s recipients=%d sent_hour=%d sent_day=%d limit_hour=%d limit_day=%d client=%s",
		login, n, hour, day, limit.Hour, limit.Day, attrs["client_address"])
	return "450 4.7.1 The sending limit of this login is reached; try again later"
}

// serve answers the requests of one connection until Postfix closes it. A
// request is name=value lines and an empty line; so is the answer.
func (p *Policy) serve(conn net.Conn, idle time.Duration) {
	defer conn.Close() //nolint:errcheck // nothing to do about it
	in := bufio.NewScanner(conn)
	attrs := map[string]string{}
	_ = conn.SetDeadline(time.Now().Add(idle))
	for in.Scan() {
		line := in.Text()
		if line != "" {
			if name, value, found := strings.Cut(line, "="); found {
				attrs[name] = value
			}
			continue
		}
		if _, err := fmt.Fprintf(conn, "action=%s\n\n", p.Decide(attrs)); err != nil {
			return
		}
		attrs = map[string]string{}
		_ = conn.SetDeadline(time.Now().Add(idle))
	}
}

func envInt(name string, fallback int) int {
	v, err := strconv.Atoi(os.Getenv(name))
	if err != nil || v < 0 {
		return fallback
	}
	return v
}

func main() {
	listen := flag.String("listen", "127.0.0.1:10031", "address Postfix asks")
	flag.Parse()
	p := &Policy{
		Counter: NewCounter(time.Now),
		Limits: &Limits{
			Default: Limit{Hour: envInt("LIMIT_HOUR", 500), Day: envInt("LIMIT_DAY", 2000)},
			path:    os.Getenv("LIMITS_FILE"),
		},
	}
	p.Limits.For("")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("mail-policy on %s: %d recipients an hour and %d a day per login",
		*listen, p.Limits.Default.Hour, p.Limits.Default.Day)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			log.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		// Postfix keeps a connection for smtpd_policy_service_max_idle (300s)
		// and opens a new one when this side closed first.
		go p.serve(conn, 10*time.Minute)
	}
}
