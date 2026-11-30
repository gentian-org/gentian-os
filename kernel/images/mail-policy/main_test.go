package main

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCounterWindows(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCounter(func() time.Time { return now })
	limit := Limit{Hour: 10, Day: 15}

	if ok, _, _ := c.Take("ada", 10, limit); !ok {
		t.Fatal("10 of 10 an hour is within the limit")
	}
	if ok, hour, _ := c.Take("ada", 1, limit); ok || hour != 10 {
		t.Fatalf("an 11th recipient in the hour is refused, got ok=%v hour=%d", ok, hour)
	}
	if ok, _, _ := c.Take("bob", 10, limit); !ok {
		t.Fatal("another login has a count of its own")
	}

	now = now.Add(61 * time.Minute)
	if ok, hour, day := c.Take("ada", 5, limit); !ok || hour != 0 || day != 10 {
		t.Fatalf("the hour has passed: ok=%v hour=%d day=%d", ok, hour, day)
	}
	if ok, _, day := c.Take("ada", 1, limit); ok || day != 15 {
		t.Fatalf("a 16th recipient in the day is refused, got ok=%v day=%d", ok, day)
	}

	now = now.Add(24 * time.Hour)
	if ok, _, day := c.Take("ada", 10, limit); !ok || day != 0 {
		t.Fatalf("the day has passed: ok=%v day=%d", ok, day)
	}
}

func TestRefusedIsNotCounted(t *testing.T) {
	c := NewCounter(time.Now)
	limit := Limit{Hour: 10}
	c.Take("ada", 8, limit)
	if ok, _, _ := c.Take("ada", 5, limit); ok {
		t.Fatal("8+5 passes 10")
	}
	if ok, hour, _ := c.Take("ada", 2, limit); !ok || hour != 8 {
		t.Fatalf("the refused message left the count at 8, got ok=%v hour=%d", ok, hour)
	}
}

func TestLimitsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits")
	write := func(text string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := &Limits{Default: Limit{500, 2000}, path: path}

	write("# newsletters\nNews@Tenant.Example 5000 50000\n", base)
	if got := l.For("news@tenant.example"); got != (Limit{5000, 50000}) {
		t.Fatalf("the login's own limit, got %+v", got)
	}
	if got := l.For("ada@tenant.example"); got != (Limit{500, 2000}) {
		t.Fatalf("the default, got %+v", got)
	}

	write("news@tenant.example many\n", base.Add(time.Second))
	if got := l.For("news@tenant.example"); got != (Limit{5000, 50000}) {
		t.Fatalf("a bad file keeps what was read before, got %+v", got)
	}

	write("", base.Add(2*time.Second))
	if got := l.For("news@tenant.example"); got != (Limit{500, 2000}) {
		t.Fatalf("the line is gone, so the default, got %+v", got)
	}
}

func TestDecide(t *testing.T) {
	p := &Policy{Counter: NewCounter(time.Now), Limits: &Limits{Default: Limit{Hour: 3}}}
	data := func(login, count string) map[string]string {
		return map[string]string{"protocol_state": "DATA", "sasl_username": login, "recipient_count": count}
	}
	if got := p.Decide(data("", "100")); got != "dunno" {
		t.Fatalf("a client that did not sign in: %q", got)
	}
	if got := p.Decide(map[string]string{"protocol_state": "RCPT", "sasl_username": "ada"}); got != "dunno" {
		t.Fatalf("another stage counts nothing: %q", got)
	}
	if got := p.Decide(data("Ada", "3")); got != "dunno" {
		t.Fatalf("within the limit: %q", got)
	}
	if got := p.Decide(data("ada", "1")); !strings.HasPrefix(got, "450 4.7.1 ") {
		t.Fatalf("over the limit, whatever the case of the login: %q", got)
	}
}

func TestServeSpeaksThePolicyProtocol(t *testing.T) {
	p := &Policy{Counter: NewCounter(time.Now), Limits: &Limits{Default: Limit{Hour: 1}}}
	client, server := net.Pipe()
	go p.serve(server, time.Minute)
	defer client.Close() //nolint:errcheck // a test

	in := bufio.NewReader(client)
	ask := func() string {
		t.Helper()
		_, err := client.Write([]byte("request=smtpd_access_policy\nprotocol_state=DATA\nsasl_username=ada\nrecipient_count=1\n\n"))
		if err != nil {
			t.Fatal(err)
		}
		action, err := in.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if blank, _ := in.ReadString('\n'); blank != "\n" {
			t.Fatalf("an answer ends with an empty line, got %q", blank)
		}
		return strings.TrimSpace(action)
	}
	if got := ask(); got != "action=dunno" {
		t.Fatalf("first message: %q", got)
	}
	if got := ask(); !strings.HasPrefix(got, "action=450 ") {
		t.Fatalf("second message on the same connection: %q", got)
	}
}
