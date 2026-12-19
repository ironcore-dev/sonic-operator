// SPDX-License-Identifier: Apache-2.0

// Package nativeprog answers the read-only and systemd commands the agent
// used to run as programs (systemctl, ip ... show, ping) without starting a
// program. The agent image contains only the agent binaries, so they go to
// systemd over the system D-Bus, to the kernel over netlink and to an ICMP
// socket instead. Each answer has the bytes the program would print, so the
// callers keep their parsers and comparisons unchanged.
//
// Run answers only the exact argv forms the agent uses. Anything else,
// among them every ip write (link set, address replace, route replace, rule
// add), is not handled and stays a program.
package nativeprog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Env is where the answers come from. Its zero value uses the real system
// bus, netlink and ICMP; tests replace parts of it with WithEnv.
type Env struct {
	// Bus connects to the system bus. The returned function closes it.
	Bus func(context.Context) (Bus, func(), error)
	// Kernel reads links, addresses, routes and rules.
	Kernel Kernel
	// Ping sends one ICMP echo request and waits for its reply.
	Ping func(ctx context.Context, req PingRequest) error
}

type envKey struct{}

// WithEnv makes Run under ctx use env; nil fields keep the real ones.
func WithEnv(ctx context.Context, env Env) context.Context {
	return context.WithValue(ctx, envKey{}, env)
}

func envOf(ctx context.Context) Env {
	env, _ := ctx.Value(envKey{}).(Env)
	if env.Bus == nil {
		env.Bus = systemBus
	}
	if env.Kernel == nil {
		env.Kernel = netlinkKernel{}
	}
	if env.Ping == nil {
		env.Ping = icmpEcho
	}
	return env
}

// ExitError is the nonzero exit status the program would have returned.
// It has ExitCode like *exec.ExitError.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// ExitCode returns the exit status.
func (e *ExitError) ExitCode() int { return e.Code }

// ErrUnsupported marks a value Run cannot print the way the program would;
// the caller fails closed instead of comparing a guess.
var ErrUnsupported = errors.New("value not representable without the program")

// Handles reports whether Run answers args.
func Handles(args []string) bool {
	_, ok := parse(args)
	return ok
}

// Run answers args when Handles(args) and writes to stdout what the program
// would print. handled is false for every other argv; nothing is done then.
func Run(ctx context.Context, args []string, stdout io.Writer) (handled bool, err error) {
	run, ok := parse(args)
	if !ok {
		return false, nil
	}
	return true, run(ctx, envOf(ctx), stdout)
}

type runFunc func(ctx context.Context, env Env, stdout io.Writer) error

func parse(args []string) (runFunc, bool) {
	if len(args) == 0 {
		return nil, false
	}
	switch args[0] {
	case "systemctl", "/usr/bin/systemctl", "/bin/systemctl":
		return parseSystemctl(args[1:])
	case "ip", "/usr/sbin/ip", "/sbin/ip", "/usr/bin/ip", "/bin/ip":
		return parseIP(args[1:])
	case "ping", "/usr/bin/ping", "/bin/ping":
		return parsePing(args[1:])
	}
	return nil, false
}

// splitOptions returns the values of the "NAME VALUE" options of args
// whose NAME is in withValue, and the other arguments in order.
func splitOptions(args []string, withValue ...string) (map[string][]string, []string, bool) {
	opts := map[string][]string{}
	var rest []string
	for i := 0; i < len(args); i++ {
		if slices.Contains(withValue, args[i]) {
			if i+1 >= len(args) {
				return nil, nil, false
			}
			opts[args[i]] = append(opts[args[i]], args[i+1])
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	return opts, rest, true
}
