// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// ErrDifferences is returned by diff when the switch differs from its
// SwitchConfig; kubectl sonic then exits with 1, like kubectl diff.
var ErrDifferences = errors.New("the switch differs from its SwitchConfig")

// ErrDiffIncomplete is returned by diff when the switch could not compare
// everything: an entry it could not read, or a SwitchConfig it cannot
// translate. kubectl sonic exits with 2 then, like on any other error.
var ErrDiffIncomplete = errors.New("the switch could not compare its SwitchConfig with the running configuration")

// Options are the plugin's global settings.
type Options struct {
	Kubeconfig string
	Context    string
	Namespace  string
	// Client, when set, is used instead of one built from the kubeconfig.
	Client client.Client
	// PollInterval is how often a command's status is read. Default 1s.
	PollInterval time.Duration
	Out          io.Writer
	// Terminal is set when Out is a terminal. Default: whether Out is an
	// *os.File on a terminal.
	Terminal *bool
	// RawOutput (--raw-output) passes a command's output (status.output)
	// on as the switch reported it, when Out is not a terminal; everything
	// else, and that output without it or on a terminal, is escaped.
	RawOutput bool
	Now       func() time.Time
}

func (o *Options) terminal() bool {
	if o.Terminal != nil {
		return *o.Terminal
	}
	f, ok := o.Out.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func (o *Options) restConfig() (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.Kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: o.Context}).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.UserAgent = "kubectl-sonic"
	return cfg, nil
}

// serverNow returns kube-apiserver's clock, from the Date header of a read
// of /version over the kubeconfig's connection; with Options.Client set (in
// tests), Options.Now.
func (o *Options) serverNow(ctx context.Context) (time.Time, error) {
	if o.Client != nil {
		return o.Now(), nil
	}
	cfg, err := o.restConfig()
	if err != nil {
		return time.Time{}, err
	}
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return time.Time{}, err
	}
	u, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return time.Time{}, err
	}
	u.Path = path.Join(u.Path, "/version")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	t, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return time.Time{}, fmt.Errorf("kube-apiserver's answer (%s) carries no usable Date header", resp.Status)
	}
	return t, nil
}

func (o *Options) client() (client.Client, error) {
	if o.Client != nil {
		return o.Client, nil
	}
	cfg, err := o.restConfig()
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := api.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// NewCommand returns the kubectl sonic command.
func NewCommand(o *Options) *cobra.Command {
	if o.Namespace == "" {
		o.Namespace = api.SwitchConfigNamespace
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	root := &cobra.Command{
		Use:   "kubectl-sonic",
		Short: "Status, diff and one-off commands for SONiC switches managed by sonic-operator",
		Long: `kubectl sonic shows the status of SONiC switches and runs one-off commands on them.

Commands are written into the switch's SwitchCommand object in kube-apiserver;
the switch's switchlet runs them and writes the result to its status. RBAC on
SwitchCommand decides who may run commands, and the API audit log records who
did. The plugin never connects to a switch.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&o.Kubeconfig, "kubeconfig", "", "Path to the kubeconfig file")
	root.PersistentFlags().StringVar(&o.Context, "context", "", "The kubeconfig context to use")
	root.PersistentFlags().StringVarP(&o.Namespace, "namespace", "n", o.Namespace, "Namespace of the SwitchConfigs and SwitchCommands")
	root.PersistentFlags().BoolVar(&o.RawOutput, "raw-output", o.RawOutput,
		"Print a command's output as the switch reported it, control characters included, when standard output is not a terminal (by default it is escaped like everything else)")
	root.SetOut(o.out())
	root.AddCommand(statusCommand(o), diffCommand(o), runCommand(o), showCommand(o), rebootCommand(o), resultCommand(o), cancelCommand(o))
	// Every error a command returns embeds what it read from the cluster;
	// it is escaped in one place (see escape.go).
	for _, c := range root.Commands() {
		if run := c.RunE; run != nil {
			c.RunE = func(cmd *cobra.Command, args []string) error { return escapeError(run(cmd, args)) }
		}
	}
	return root
}

// out is where the plugin prints: everything written to it is escaped.
func (o *Options) out() io.Writer {
	return &escapingWriter{w: o.rawOut()}
}

// rawOut is Out without escaping, only for a command's output with
// --raw-output to something other than a terminal.
func (o *Options) rawOut() io.Writer {
	if o.Out == nil {
		return io.Discard
	}
	return o.Out
}

func statusCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "status [SWITCH]",
		Short: "Show the fleet, or one switch",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return FleetStatus(cmd.Context(), c, o.Namespace, o.out())
			}
			return SwitchStatus(cmd.Context(), c, o.Namespace, args[0], o.out())
		},
	}
}

type runFlags struct {
	iface, vrf string
	timeout    time.Duration
	wait       time.Duration
	validFor   time.Duration
	noWait     bool
}

func (f *runFlags) add(cmd *cobra.Command, args bool) {
	if args {
		cmd.Flags().StringVar(&f.iface, "interface", "", "Interface of ShowInterface, e.g. Ethernet0")
		cmd.Flags().StringVar(&f.vrf, "vrf", "", "VRF of ShowIPRoute")
	}
	cmd.Flags().DurationVar(&f.timeout, "timeout", switchcommand.DefaultTimeout, "Run time limit of the command on the switch (1s to 5m)")
	cmd.Flags().DurationVar(&f.wait, "wait", 0, "How long to wait for the result; default the timeout plus 30s")
	cmd.Flags().BoolVar(&f.noWait, "no-wait", false, "Issue the command and return without waiting for the result")
	cmd.Flags().DurationVar(&f.validFor, "valid-for", switchcommand.DefaultValidity,
		"How long the switch may still start the command after it was issued (1s to 1h); a switch that comes to it later refuses it as Expired")
}

func (f *runFlags) request(o *Options, command api.SwitchCommandName) (api.SwitchCommandRequest, error) {
	if f.timeout < time.Second || f.timeout > switchcommand.MaxTimeout {
		return api.SwitchCommandRequest{}, fmt.Errorf("--timeout %s is outside 1s to %s", f.timeout, switchcommand.MaxTimeout)
	}
	if f.validFor < time.Second || f.validFor > api.SwitchCommandMaxValidity {
		return api.SwitchCommandRequest{}, fmt.Errorf("--valid-for %s is outside 1s to %s", f.validFor, api.SwitchCommandMaxValidity)
	}
	now := o.Now()
	req := api.SwitchCommandRequest{ID: NewRequestID(now), Command: command, Interface: f.iface, VRF: f.vrf, TimeoutSeconds: int32(f.timeout / time.Second)}
	return WithValidity(req, now, f.validFor), nil
}

// execute issues req and, unless asked not to, waits for its result.
func (o *Options) execute(ctx context.Context, switchName string, req api.SwitchCommandRequest, f *runFlags) (*api.SwitchCommandStatus, error) {
	c, err := o.client()
	if err != nil {
		return nil, err
	}
	if _, err := Issue(ctx, c, o.Namespace, switchName, req); err != nil {
		return nil, err
	}
	if f.noWait {
		_, _ = fmt.Fprintf(o.out(), "request %s (%s) issued to %s; the switch starts it only until %s, and refuses it as Expired after that. kubectl sonic cancel %s removes it\n",
			EscapeLine(req.ID), EscapeLine(string(req.Command)), EscapeLine(switchName), req.NotAfter.UTC().Format(time.RFC3339), EscapeLine(switchName))
		return nil, nil
	}
	wait := f.wait
	if wait <= 0 {
		wait = switchcommand.Timeout(&req) + 30*time.Second
	}
	st, err := Wait(ctx, c, o.Namespace, switchName, req.ID, wait, o.PollInterval)
	if err == nil {
		return st, nil
	}
	// Given up or interrupted: a request the switch has not started must not
	// run later, at a time nobody planned. Best effort: the switch may start
	// it in between, and the removal itself may fail.
	why := "giving up"
	if ctx.Err() != nil {
		why = "interrupted"
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	w, werr := Withdraw(wctx, c, o.Namespace, switchName, req.ID)
	switch {
	case werr != nil:
		return nil, fmt.Errorf("%w; %s, removing request %s failed (%v): the switch may still start it until %s; remove it with kubectl sonic cancel %s",
			err, why, req.ID, werr, req.NotAfter.UTC().Format(time.RFC3339), switchName)
	case w == Withdrawn:
		return nil, fmt.Errorf("%w; %s, request %s was removed before the switch reported starting it (best effort: the switch does not start it now)", err, why, req.ID)
	case w == AlreadyStarted:
		return nil, fmt.Errorf("%w; %s, request %s was already started by the switch and runs to its end; kubectl sonic result %s shows it", err, why, req.ID, switchName)
	}
	return nil, fmt.Errorf("%w; %s, request %s is no longer pending", err, why, req.ID)
}

// printResult prints a finished request and returns an error unless it
// succeeded. The output is passed on as the switch reported it only with
// --raw-output to something other than a terminal; otherwise, and
// everything else always, it is escaped.
func (o *Options) printResult(switchName string, st *api.SwitchCommandStatus) error {
	out := o.out()
	if st.Output != "" {
		w := out
		if o.RawOutput && !o.terminal() {
			w = o.rawOut()
		}
		_, _ = fmt.Fprint(w, st.Output)
		if !strings.HasSuffix(st.Output, "\n") {
			_, _ = fmt.Fprintln(w)
		}
	}
	if st.OutputTruncated {
		_, _ = fmt.Fprintf(out, "[output cut at %d of %d bytes]\n", len(st.Output), st.OutputBytes)
	}
	if st.Phase != api.SwitchCommandSucceeded {
		// Escaped to one line (see escapedError).
		return escapeError(fmt.Errorf("%s on %s: %s %s: %s", st.Command, switchName, st.Phase, st.Reason, st.Message))
	}
	if st.Message != "" {
		_, _ = fmt.Fprintf(out, "[%s]\n", EscapeLine(st.Message))
	}
	return nil
}

func commandNames() []string {
	defs := switchcommand.Definitions()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, string(d.Name))
	}
	return out
}

func runCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var help strings.Builder
	for _, d := range switchcommand.Definitions() {
		fmt.Fprintf(&help, "  %-15s %s\n", d.Name, d.Help)
	}
	cmd := &cobra.Command{
		Use:       "run SWITCH COMMAND",
		Short:     "Run one command of the allowlist on a switch",
		Long:      "Run one command of the allowlist on a switch. Commands:\n" + help.String(),
		Args:      cobra.ExactArgs(2),
		ValidArgs: commandNames(),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := f.request(o, api.SwitchCommandName(args[1]))
			if err != nil {
				return err
			}
			if req.Command == api.SwitchCommandReboot {
				return errors.New("use kubectl sonic reboot to reboot a switch")
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return o.printResult(args[0], st)
		},
	}
	f.add(cmd, true)
	return cmd
}

// showAliases map kubectl sonic show's words to commands.
var showAliases = map[string]api.SwitchCommandName{
	"version":     api.SwitchCommandShowVersion,
	"interfaces":  api.SwitchCommandShowInterfaces,
	"interface":   api.SwitchCommandShowInterface,
	"ports":       api.SwitchCommandShowPorts,
	"bgp-summary": api.SwitchCommandShowBGPSummary,
	"ip-route":    api.SwitchCommandShowIPRoute,
}

func showCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	cmd := &cobra.Command{
		Use:   "show SWITCH version|interfaces|interface NAME|ports|bgp-summary|ip-route",
		Short: "Run a read-only show command on a switch",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, ok := showAliases[args[1]]
			if !ok {
				return fmt.Errorf("unknown show command %q", args[1])
			}
			if len(args) == 3 {
				if name != api.SwitchCommandShowInterface {
					return fmt.Errorf("show %s takes no argument", args[1])
				}
				f.iface = args[2]
			}
			req, err := f.request(o, name)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return o.printResult(args[0], st)
		},
	}
	f.add(cmd, true)
	return cmd
}

func diffCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var raw bool
	cmd := &cobra.Command{
		Use:   "diff SWITCH",
		Short: "Compare the switch's SwitchConfig with its running configuration",
		Long: `Compare the switch's SwitchConfig with its running configuration. The
switch translates its SwitchConfig and reads every entry back from the running
configuration; secret values are never shown. Exits with 1 when they differ,
and with 2 when the switch could not compare an entry or translate the
SwitchConfig, or on any other error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := f.request(o, api.SwitchCommandDiff)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			if st.Phase != api.SwitchCommandSucceeded {
				return o.printResult(args[0], st)
			}
			rep, err := ParseDiff(st.Output)
			if err != nil {
				return err
			}
			if raw {
				// Valid JSON, with every control character escaped.
				b, err := escapeJSON([]byte(st.Output))
				if err != nil {
					return err
				}
				_, _ = o.out().Write(b)
			} else {
				PrintDiff(o.out(), rep)
			}
			return DiffResult(rep)
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&raw, "raw", false, "Print the switch's diff report as JSON, with control characters in its strings escaped; the exit code is the same as without --raw")
	return cmd
}

// DiffResult is the error kubectl sonic diff returns for a report:
// ErrDiffIncomplete when the switch could not compare everything (exit 2),
// ErrDifferences when it differs (exit 1), nil when it is in sync.
func DiffResult(rep *switchcommand.DiffReport) error {
	errorEntries := 0
	for _, e := range rep.Entries {
		if e.State == switchcommand.DiffError {
			errorEntries++
		}
	}
	switch {
	case rep.NotTranslated != "":
		return fmt.Errorf("%w: the switch cannot translate its SwitchConfig", ErrDiffIncomplete)
	case errorEntries > 0:
		return fmt.Errorf("%w: %d entries could not be read", ErrDiffIncomplete, errorEntries)
	case !rep.InSync():
		return ErrDifferences
	}
	return nil
}

func rebootCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var yes bool
	cmd := &cobra.Command{
		Use:   "reboot SWITCH --yes",
		Short: "Cold-reboot a switch (needs the write ceiling group reboot on the switch)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errors.New("rebooting interrupts traffic through the switch; repeat with --yes")
			}
			req, err := f.request(o, api.SwitchCommandReboot)
			if err != nil {
				return err
			}
			st, err := o.execute(cmd.Context(), args[0], req, f)
			if err != nil || st == nil {
				return err
			}
			return o.printResult(args[0], st)
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the reboot")
	return cmd
}

func resultCommand(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "result SWITCH",
		Short: "Print the result of the switch's last command",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			sc := &api.SwitchCommand{}
			if err := c.Get(cmd.Context(), client.ObjectKey{Namespace: o.Namespace, Name: args[0]}, sc); err != nil {
				return err
			}
			if sc.Status.RequestID == "" {
				return fmt.Errorf("switch %s has not reported a command", args[0])
			}
			_, _ = fmt.Fprintf(o.out(), "# request %s %s: %s %s\n", EscapeLine(sc.Status.RequestID), EscapeLine(string(sc.Status.Command)), EscapeLine(string(sc.Status.Phase)), EscapeLine(sc.Status.Reason))
			return o.printResult(args[0], &sc.Status)
		},
	}
}

func cancelCommand(o *Options) *cobra.Command {
	var abandon bool
	cmd := &cobra.Command{
		Use:   "cancel SWITCH [--abandon]",
		Short: "Remove the pending request before the switch starts it; a request the switch is running cannot be cancelled (exit 2)",
		Long: `Remove the pending request of the switch's SwitchCommand if the switch has
not started it (it never runs then), or if the switch finished it. A request
the switch started and has not finished cannot be cancelled: cancel leaves it
in place and exits with 2.

--abandon also removes a started request that the switch has not reported by
the time it should have: its timeout plus 15 minutes after kube-apiserver
recorded the status write that started it, on kube-apiserver's clock (never
the switch's, which may be off). It is for a switch that does not come back
after a reboot, a result the switch gave up, a Switch that is gone, or a
switch that does not serve the SwitchCommand. It does not stop the request;
it may still be running, or may have run. It records the request in the
annotation ` + AnnotationAbandoned + `. The switch never runs a Reboot id it
started again, but a new command gets a new id: a new Reboot after an
abandoned one reboots the switch again once it is back. The check is advisory:
whoever may edit the SwitchCommand can remove spec.request without it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := o.client()
			if err != nil {
				return err
			}
			var res Cancellation
			if abandon {
				// The overdue check compares two times of kube-apiserver's
				// clock, never the switch's or this machine's.
				now, err := o.serverNow(cmd.Context())
				if err != nil {
					return fmt.Errorf("reading kube-apiserver's clock for --abandon: %w", err)
				}
				res, err = Abandon(cmd.Context(), c, o.Namespace, args[0], now)
				if err != nil {
					return err
				}
			} else {
				res, err = Cancel(cmd.Context(), c, o.Namespace, args[0])
			}
			id, command, name := EscapeLine(res.ID), EscapeLine(string(res.Command)), EscapeLine(args[0])
			switch {
			case err != nil:
				return err
			case res.ID == "":
				_, _ = fmt.Fprintf(o.out(), "%s has no pending request\n", name)
			case res.Abandoned:
				started := "at an unknown time"
				if res.StartedAt != nil {
					started = "by " + res.StartedAt.UTC().Format(time.RFC3339) + " (kube-apiserver's clock)"
				}
				_, _ = fmt.Fprintf(o.out(), "WARNING: request %s (%s) on %s was abandoned: the switch started it %s and has not reported it. "+
					"It was removed from the SwitchCommand but NOT stopped: it may still be running, or may have run (a Reboot may have rebooted the switch). "+
					"The switch does not run this id again, but a new command gets a new id: a new Reboot reboots the switch again once it is back. Annotation %s records it\n",
					id, command, name, started, AnnotationAbandoned)
			case res.Phase == "":
				_, _ = fmt.Fprintf(o.out(), "request %s removed from %s before the switch reported starting it; the switch does not start it now\n", id, name)
			default:
				_, _ = fmt.Fprintf(o.out(), "request %s had already finished on %s (%s); removed it, nothing was cancelled\n", id, name, EscapeLine(string(res.Phase)))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&abandon, "abandon", false, "Also remove a request the switch started and has not reported by its timeout plus 15m after kube-apiserver recorded its start; it is not stopped")
	return cmd
}
