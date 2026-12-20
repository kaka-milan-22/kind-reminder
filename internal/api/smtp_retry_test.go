package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"crontab-reminder/internal/model"
	"crontab-reminder/internal/notifier"
	"crontab-reminder/internal/store"
)

// The first recipient is accepted, then the relay disconnects instead of
// sending 221. The second recipient gets one negative final DATA response,
// then a 250 followed by a stalled QUIT.
func acceptTestMail(conn net.Conn, deliveries *[]string) error {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	smtp := textproto.NewConn(conn)
	if err := smtp.PrintfLine("220 local fixture"); err != nil {
		return err
	}
	var recipient string
	for {
		line, err := smtp.ReadLine()
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(line, "EHLO "), strings.HasPrefix(line, "MAIL FROM:"):
			err = smtp.PrintfLine("250 OK")
		case strings.HasPrefix(line, "RCPT TO:"):
			recipient = strings.TrimPrefix(line, "RCPT TO:")
			err = smtp.PrintfLine("250 OK")
		case line == "DATA":
			if err := smtp.PrintfLine("354 send message"); err != nil {
				return err
			}
			if _, err := smtp.ReadDotBytes(); err != nil {
				return err
			}
			retry := recipient == "<retry@example.invalid>" && !slices.Contains(*deliveries, recipient)
			*deliveries = append(*deliveries, recipient)
			if retry {
				return smtp.PrintfLine("451 temporary rejection")
			}
			err = smtp.PrintfLine("250 accepted")
		case line == "QUIT":
			if recipient == "<retry@example.invalid>" {
				// The sender must bound QUIT cleanup and close on its own,
				// well before the step or test fixture deadline.
				if _, err := smtp.ReadLine(); !errors.Is(err, io.EOF) {
					return fmt.Errorf("waiting for bounded QUIT cleanup: %v", err)
				}
			}
			return nil
		default:
			return fmt.Errorf("unexpected SMTP command %q", line)
		}
		if err != nil {
			return err
		}
	}
}

func TestSendRetriesOnlyMailRejectedBeforeDataAcknowledgment(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "smtp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"accepted", "retry"} {
		ch := model.ChannelResource{ID: id, Type: model.ChannelEmail, Config: []byte(`{"to":"` + id + `@example.invalid"}`)}
		if err := st.CreateChannelResource(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var deliveries []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			if err := acceptTestMail(conn, &deliveries); err != nil {
				t.Error(err)
			}
		}
	}()

	mailer := notifier.NewEmailNotifier(notifier.EmailConfig{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, From: "sender@example.invalid",
	})
	s := New(st, "test", StatsConfig{}, notifier.Registry{"email": mailer}, nil)
	s.pipeline.Backoff = func(int) time.Duration { return time.Millisecond }
	rec := testPost(t.Context(), s.Router(), "/send", `{"steps":[
		{"step_id":"mail","type":"notification","retry":2,"timeout":10,"config":{"channels":["accepted","retry"]}}
	]}`)
	s.Shutdown(t.Context())
	ln.Close()
	<-done
	var resp sendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 || resp.Status != "success" ||
		len(resp.Steps) != 1 || resp.Steps[0].Stdout != "2/2 channels sent" || resp.Steps[0].Error != "" {
		t.Fatalf("unexpected result %s, %v", rec.Body, err)
	}
	want := []string{"<accepted@example.invalid>", "<retry@example.invalid>", "<retry@example.invalid>"}
	if !slices.Equal(deliveries, want) {
		t.Fatalf("SMTP DATA attempts %v, want %v", deliveries, want)
	}
}
