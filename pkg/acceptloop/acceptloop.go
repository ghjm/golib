// Package acceptloop dispatches accepted connections to concurrent handlers.
package acceptloop

import (
	"context"
	"errors"
	"net"
	"time"

	log "github.com/sirupsen/logrus"
)

// Run owns li and closes it on return or cancellation. Each handler owns its
// connection. Run returns nil on cancellation or listener closure.
func Run(ctx context.Context, li net.Listener, handle func(context.Context, net.Conn)) error {
	closeListener := func() { _ = li.Close() }
	stop := context.AfterFunc(ctx, closeListener)
	defer func() {
		if stop() {
			closeListener()
		}
	}()

	const initialDelay = 5 * time.Millisecond
	delay := initialDelay
	for ctx.Err() == nil {
		conn, err := li.Accept()
		if err == nil {
			if ctx.Err() != nil {
				_ = conn.Close()
				return nil
			}
			delay = initialDelay
			go handle(ctx, conn)
			continue
		}
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			return nil
		}
		var temporary interface{ Temporary() bool }
		if !errors.As(err, &temporary) || !temporary.Temporary() {
			return err
		}
		log.Warnf("accept error: %s; retrying in %v", err, delay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(2*delay, time.Second)
	}
	return nil
}
