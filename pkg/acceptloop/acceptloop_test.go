package acceptloop

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

type listener struct {
	net.Listener
	accept func() (net.Conn, error)
	closed chan struct{}
}

func (l *listener) Accept() (net.Conn, error) { return l.accept() }
func (l *listener) Close() error {
	close(l.closed)
	return nil
}

func TestAcceptErrors(t *testing.T) {
	permanent := errors.New("permanent")
	for _, tc := range []struct{ err, want error }{
		{fmt.Errorf("accept: %w", net.ErrClosed), nil},
		{permanent, permanent},
	} {
		l := &listener{closed: make(chan struct{}), accept: func() (net.Conn, error) {
			return nil, tc.err
		}}
		if err := Run(t.Context(), l, nil); err != tc.want {
			t.Fatalf("got %v, want %v", err, tc.want)
		}
	}
}

type retryError struct{}

func (retryError) Error() string   { return "retry" }
func (retryError) Temporary() bool { return true }

func TestCancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		l := &listener{closed: make(chan struct{}), accept: func() (net.Conn, error) {
			calls++
			return nil, retryError{}
		}}
		done := make(chan error, 1)
		go func() { done <- Run(ctx, l, nil) }()
		time.Sleep(6 * time.Millisecond)
		synctest.Wait()
		if calls != 2 {
			t.Fatalf("got %d attempts, want 2", calls)
		}
		start := time.Now()
		cancel()
		if err := <-done; err != nil || time.Since(start) != 0 {
			t.Fatalf("cancellation took %v, error %v", time.Since(start), err)
		}
	})
}

func TestCancelDuringAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := &listener{closed: make(chan struct{})}
		server, client := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Errorf("closing client: %v", err)
			}
		}()
		l.accept = func() (net.Conn, error) {
			l.accept = func() (net.Conn, error) {
				<-l.closed
				return nil, net.ErrClosed
			}
			return server, nil
		}
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, l, func(ctx context.Context, c net.Conn) {
				_ = c.Close()
				<-ctx.Done()
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
