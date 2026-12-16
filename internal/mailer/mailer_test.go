/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package mailer

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func data(kv ...string) map[string][]byte {
	out := map[string][]byte{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = []byte(kv[i+1])
	}
	return out
}

func TestSettingsAreReadAsThePlatformWritesThem(t *testing.T) {
	s, err := SettingsFromSecret(data("smtp_configure", "true", "smtp_host", "mail.example.org", "smtp_user", "gentian-system@example.org", "smtp_password", "pw", "smtp_starttls", "true"), "example.org")
	if err != nil {
		t.Fatal(err)
	}
	if s.Port != "587" || s.From != "noreply@example.org" || !s.StartTLS || s.SSL {
		t.Fatalf("settings = %+v", s)
	}
	s, err = SettingsFromSecret(data("smtp_configure", "true", "smtp_host", "relay", "smtp_port", "465", "smtp_user", "u", "smtp_password", "p", "smtp_from", "ops@corp.example", "smtp_ssl", "true"), "")
	if err != nil || !s.SSL || s.StartTLS || s.From != "ops@corp.example" {
		t.Fatalf("relay settings = %+v %v", s, err)
	}
	for _, bad := range []map[string][]byte{
		data("smtp_host", "mail", "smtp_user", "u", "smtp_password", "p"),
		data("smtp_configure", "true", "smtp_host", "", "smtp_user", "u", "smtp_password", "p"),
		data("smtp_configure", "true", "smtp_host", "mail", "smtp_user", "u"),
	} {
		if _, err := SettingsFromSecret(bad, "example.org"); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("SettingsFromSecret(%v) = %v", bad, err)
		}
	}
}

func TestTheMessageIsRFC5322(t *testing.T) {
	at := time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC)
	body, err := Render("noreply@example.org", Message{To: []string{"a@example.org", "b@example.org"}, Subject: "Release v0.5.1 ist da", Text: "Line one\nLine two\n"}, at)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	for _, want := range []string{
		"From: noreply@example.org\r\n",
		"To: a@example.org, b@example.org\r\n",
		"Subject: Release v0.5.1 ist da\r\n",
		"Date: Fri, 13 Nov 2026 08:00:00 +0000\r\n",
		"@example.org>\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n",
		"\r\n\r\nLine one\r\nLine two\r\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("message lacks %q:\n%s", want, s)
		}
	}
	if _, err := Render("noreply@example.org", Message{Subject: "x"}, at); err == nil {
		t.Error("no recipient must be refused")
	}
	if _, err := Render("noreply@example.org", Message{To: []string{"a@example.org"}}, at); err == nil {
		t.Error("no subject must be refused")
	}
	for _, bad := range []Message{
		{To: []string{"a@example.org\r\nBcc: x@evil.example"}, Subject: "s"},
		{To: []string{"Eve <a@example.org>"}, Subject: "s"},
		{To: []string{"a@example.org, b@example.org"}, Subject: "s"},
		{To: []string{"a@example.org"}, Subject: "s\r\nBcc: x@evil.example"},
	} {
		if _, err := Render("noreply@example.org", bad, at); err == nil {
			t.Errorf("Render(%+v) must be refused", bad)
		}
	}
	if _, err := Render("noreply@example.org\r\nX: y", Message{To: []string{"a@example.org"}, Subject: "s"}, at); err == nil {
		t.Error("a sender with a line break must be refused")
	}
}

// A server that offers no STARTTLS gets no password.
func TestSendRefusesACleartextServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	seen := make(chan string, 8)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		r := bufio.NewReader(conn)
		_, _ = conn.Write([]byte("220 plain.example ESMTP\r\n"))
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			seen <- strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(strings.ToUpper(line), "EHLO"):
				_, _ = conn.Write([]byte("250-plain.example\r\n250 AUTH PLAIN LOGIN\r\n"))
			case strings.HasPrefix(strings.ToUpper(line), "QUIT"):
				_, _ = conn.Write([]byte("221 bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("250 ok\r\n"))
			}
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = Send(ctx, Settings{Host: host, Port: port, Username: "u", Password: "secret", From: "noreply@example.org", StartTLS: true},
		Message{To: []string{"a@example.org"}, Subject: "s", Text: "t"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("Send = %v, want a STARTTLS refusal", err)
	}
	close(seen)
	for line := range seen {
		if strings.Contains(line, "secret") || strings.HasPrefix(strings.ToUpper(line), "AUTH") {
			t.Fatalf("the password or AUTH went over the wire in the clear: %q", line)
		}
	}
}

// certificateFor is a self-signed server certificate for one DNS name, and
// the pool that trusts it.
func certificateFor(t *testing.T, name string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// submissionServer answers one connection as a submission server that offers
// STARTTLS with the given certificate. It reports the name the client asked
// for in the TLS handshake and every line it read after it.
func submissionServer(t *testing.T, cert tls.Certificate) (addr string, asked <-chan string, lines <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	name, seen := make(chan string, 1), make(chan string, 32)
	go func() {
		defer close(seen)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		r := bufio.NewReader(conn)
		say := func(text string) { _, _ = conn.Write([]byte(text + "\r\n")) }
		say("220 mail ESMTP")
		secure, inData := false, false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if secure {
				seen <- line
			}
			upper := strings.ToUpper(line)
			switch {
			case inData:
				if line == "." {
					inData = false
					say("250 queued")
				}
			case strings.HasPrefix(upper, "EHLO") && !secure:
				say("250-mail")
				say("250 STARTTLS")
			case strings.HasPrefix(upper, "EHLO"):
				say("250-mail")
				say("250 AUTH PLAIN LOGIN")
			case strings.HasPrefix(upper, "STARTTLS"):
				say("220 go ahead")
				server := tls.Server(conn, &tls.Config{
					MinVersion: tls.VersionTLS12,
					GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
						name <- hello.ServerName
						return &cert, nil
					},
				})
				if err := server.Handshake(); err != nil {
					return
				}
				conn, r, secure = server, bufio.NewReader(server), true
			case strings.HasPrefix(upper, "AUTH"):
				say("235 authenticated")
			case strings.HasPrefix(upper, "DATA"):
				inData = true
				say("354 end with a dot")
			case strings.HasPrefix(upper, "QUIT"):
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().String(), name, seen
}

// A server reached at an address that is not its name is still held to its
// name: the connection goes to Dial, the certificate is verified against
// Host.
func TestSendDialsOneAddressAndVerifiesAnotherName(t *testing.T) {
	const name = "submission.example.test"
	cert, pool := certificateFor(t, name)
	rootCAs = pool
	t.Cleanup(func() { rootCAs = nil })

	addr, asked, lines := submissionServer(t, cert)
	dial, port, _ := net.SplitHostPort(addr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	settings := Settings{Host: name, Dial: dial, Port: port, Username: "u", Password: "secret", From: "noreply@example.test", StartTLS: true}
	if err := Send(ctx, settings, Message{To: []string{"a@example.test"}, Subject: "s", Text: "t"}); err != nil {
		t.Fatalf("Send to %s as %s = %v", addr, name, err)
	}
	if got := <-asked; got != name {
		t.Fatalf("the handshake asked for %q, want the server's name %q", got, name)
	}
	var authenticated, delivered bool
	for line := range lines {
		authenticated = authenticated || strings.HasPrefix(strings.ToUpper(line), "AUTH")
		delivered = delivered || line == "."
	}
	if !authenticated || !delivered {
		t.Fatalf("authenticated %v, delivered %v: the message did not go through", authenticated, delivered)
	}

	// The same address under a certificate for another name is refused,
	// before any password.
	other, _ := certificateFor(t, "postfix-dev.system-mail.svc.cluster.local")
	rootCAs.AddCert(other.Leaf)
	addr, _, lines = submissionServer(t, other)
	dial, port, _ = net.SplitHostPort(addr)
	settings.Dial, settings.Port = dial, port
	err := Send(ctx, settings, Message{To: []string{"a@example.test"}, Subject: "s", Text: "t"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("Send under a certificate for another name = %v, want a failed handshake", err)
	}
	for line := range lines {
		t.Fatalf("the client went on after a certificate for another name: %q", line)
	}
}
