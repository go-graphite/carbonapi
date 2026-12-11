package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"time"
)

type runner struct {
	name string
	cmd  *exec.Cmd
	out  bytes.Buffer
	done chan struct{}
	err  error
}

func startApp(app App) (*runner, error) {
	r := &runner{
		name: app.Name,
		cmd:  exec.Command(app.Binary, app.Args...),
		done: make(chan struct{}),
	}
	r.cmd.Stdout = &r.out
	r.cmd.Stderr = &r.out
	if err := r.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", app.Name, err)
	}
	go func() {
		r.err = r.cmd.Wait()
		close(r.done)
	}()
	return r, nil
}

func (r *runner) finish() {
	_ = r.cmd.Process.Kill()
	<-r.done
}

func (r *runner) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func waitForApps(ctx context.Context, apps []*runner, queries []Query) error {
	addresses := make(map[string]struct{})
	for _, q := range queries {
		u, err := url.Parse(q.Endpoint)
		if err != nil {
			return fmt.Errorf("parse test endpoint %q: %w", q.Endpoint, err)
		}
		port := u.Port()
		if port == "" {
			switch u.Scheme {
			case "http":
				port = "80"
			case "https":
				port = "443"
			default:
				return fmt.Errorf("no port for test endpoint %q", q.Endpoint)
			}
		}
		addresses[net.JoinHostPort(u.Hostname(), port)] = struct{}{}
	}

	dialer := net.Dialer{Timeout: 50 * time.Millisecond}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, app := range apps {
			if app.exited() {
				return fmt.Errorf("%s exited before readiness: %v", app.name, app.err)
			}
		}

		for address := range addresses {
			conn, err := dialer.DialContext(ctx, "tcp", address)
			if err == nil {
				_ = conn.Close()
				delete(addresses, address)
			}
		}
		if len(addresses) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for test endpoints %v: %w", addresses, ctx.Err())
		case <-ticker.C:
		}
	}
}
