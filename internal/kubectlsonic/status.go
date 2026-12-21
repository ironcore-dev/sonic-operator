// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// switchView is what status shows of one switch.
type switchView struct {
	name    string
	sw      *api.Switch
	config  *api.SwitchConfig
	command *api.SwitchCommand
}

// FleetStatus prints one line per switch: every Switch, and every
// SwitchConfig or SwitchCommand in namespace without one.
func FleetStatus(ctx context.Context, c client.Reader, namespace string, out io.Writer) error {
	out = escaping(out)
	views := map[string]*switchView{}
	view := func(name string) *switchView {
		if views[name] == nil {
			views[name] = &switchView{name: name}
		}
		return views[name]
	}
	switches := &api.SwitchList{}
	if err := c.List(ctx, switches); err != nil {
		return fmt.Errorf("list Switches: %w", err)
	}
	for i := range switches.Items {
		view(switches.Items[i].Name).sw = &switches.Items[i]
	}
	configs := &api.SwitchConfigList{}
	if err := c.List(ctx, configs, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list SwitchConfigs: %w", err)
	}
	for i := range configs.Items {
		view(configs.Items[i].Name).config = &configs.Items[i]
	}
	commands := &api.SwitchCommandList{}
	if err := c.List(ctx, commands, client.InNamespace(namespace)); err != nil {
		// Reading commands is optional for the fleet view.
		if !apierrors.IsForbidden(err) && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
			return fmt.Errorf("list SwitchCommands: %w", err)
		}
	}
	for i := range commands.Items {
		view(commands.Items[i].Name).command = &commands.Items[i]
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SWITCH\tSTATE\tDELIVERY\tCONNECTED\tCONFIG\tAPPLIED\tFAILED\tCONFIGURED\tCOMMAND")
	for _, name := range slices.Sorted(maps.Keys(views)) {
		v := views[name]
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", cells(esc(name), esc(v.state()), esc(v.delivery()), esc(v.connected()), esc(v.configGeneration()),
			esc(v.applied()), esc(v.failed()), esc(v.configured()), esc(v.lastCommand()))...)
	}
	return w.Flush()
}

// SwitchStatus prints the status of one switch.
func SwitchStatus(ctx context.Context, c client.Reader, namespace, name string, out io.Writer) error {
	out = escaping(out)
	v := &switchView{name: name}
	sw := &api.Switch{}
	switch err := c.Get(ctx, client.ObjectKey{Name: name}, sw); {
	case err == nil:
		v.sw = sw
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("read Switch %s: %w", name, err)
	}
	sc := &api.SwitchConfig{}
	switch err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sc); {
	case err == nil:
		v.config = sc
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("read SwitchConfig %s/%s: %w", namespace, name, err)
	}
	cmd := &api.SwitchCommand{}
	switch err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cmd); {
	case err == nil:
		v.command = cmd
	case !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) && !meta.IsNoMatchError(err):
		return fmt.Errorf("read SwitchCommand %s/%s: %w", namespace, name, err)
	}
	if v.sw == nil && v.config == nil && v.command == nil {
		return fmt.Errorf("switch %s not found: no Switch, SwitchConfig or SwitchCommand of that name", name)
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	// k is the plugin's own text; val is escaped by the caller.
	row := func(k string, val escaped) { _, _ = fmt.Fprintf(w, "%s:\t%s\n", k, val) }
	row("Switch", esc(name))
	if v.sw != nil {
		row("State", esc(v.state()))
		row("Delivery", esc(v.delivery()))
		if v.sw.Spec.Paused {
			paused := "yes: the manager starts no new write to the switch; set spec.paused to false to resume"
			if v.sw.Spec.PauseReason != "" {
				paused = fmt.Sprintf("yes (%s): the manager starts no new write to the switch; set spec.paused to false to resume", v.sw.Spec.PauseReason)
			}
			row("Paused", esc(paused))
		}
		row("Provisioning generation", esc(fmt.Sprintf("%d (enrolled %d)", v.sw.Spec.ProvisioningGeneration, v.sw.Status.EnrolledProvisioningGeneration)))
		if v.sw.Status.SKU != "" || v.sw.Status.FirmwareVersion != "" {
			row("SKU / firmware", esc(strings.TrimSpace(v.sw.Status.SKU+" "+v.sw.Status.FirmwareVersion)))
		}
	} else {
		row("Switch object", esc("missing"))
	}
	if v.config != nil {
		row("SwitchConfig generation", esc(v.configGeneration()))
		row("Applied / attempted / failed", esc(fmt.Sprintf("%d / %d / %d", v.config.Status.AppliedGeneration, v.config.Status.AttemptedGeneration, v.config.Status.FailedGeneration)))
		if d := v.config.Status.Driver; d != nil {
			row("Driver", esc(strings.TrimSpace(fmt.Sprintf("%s %s", d.Name, d.Version))))
		}
	} else {
		row("SwitchConfig", esc("none"))
	}
	if v.command != nil {
		if r := v.command.Spec.Request; r != nil {
			valid := ""
			if r.NotAfter != nil {
				valid = ", the switch starts it only until " + r.NotAfter.UTC().Format(time.RFC3339)
			}
			row("Pending request", esc(fmt.Sprintf("%s %s (%s%s)", r.ID, r.Command, phaseOf(v.command, r.ID), valid)))
		}
		if st := v.command.Status; st.RequestID != "" {
			row("Last command", esc(fmt.Sprintf("%s %s: %s %s", st.RequestID, st.Command, st.Phase, st.Reason)))
		}
		if a := v.command.Annotations[AnnotationAbandoned]; a != "" {
			// Anyone who may write the SwitchCommand can write it.
			row("Abandoned request (annotation, a claim)", esc(a))
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if v.sw != nil {
		printConditions(out, "Switch conditions", v.sw.Status.Conditions)
	}
	if v.config != nil {
		printConditions(out, "SwitchConfig conditions", v.config.Status.Conditions)
	}
	return nil
}

func printConditions(out io.Writer, title string, conditions []metav1.Condition) {
	if len(conditions) == 0 {
		return
	}
	_, _ = fmt.Fprintf(out, "%s:\n", title)
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "  TYPE\tSTATUS\tREASON\tGENERATION\tMESSAGE")
	for _, c := range conditions {
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", cells(esc(c.Type), esc(string(c.Status)), esc(c.Reason), esc(fmt.Sprint(c.ObservedGeneration)), oneLine(c.Message, 120))...)
	}
	_ = w.Flush()
}

// escaped is text escaped to one line (see EscapeLine), printed as it is.
// Only esc and oneLine make one from text read from the cluster, and the
// table printers take only escaped cells, so that a value is escaped
// exactly once: escaping it twice takes an explicit conversion back to
// string.
type escaped string

// esc returns s escaped to one line (see EscapeLine).
func esc(s string) escaped { return escaped(EscapeLine(s)) }

// cells returns the cells of one table row. Each is escaped before it
// reaches tabwriter: EscapeLine escapes the control characters, among them
// the ones tabwriter acts on (vertical tab, form feed, carriage return), a
// byte that is not UTF-8, such as tabwriter's escape byte 0xff, and tab and
// newline, so that a value from the cluster can add neither a column nor a
// row. The only real tabs and newlines of a table are the ones the plugin
// writes between cells.
func cells(values ...escaped) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// oneLine returns s on one line of at most n bytes, escaped (see
// EscapeLineCut): runs of white space are one space, and a cut falls
// between runes and escapes.
func oneLine(s string, n int) escaped {
	return escaped(EscapeLineCut(strings.Join(strings.Fields(s), " "), n))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (v *switchView) state() string {
	if v.sw == nil {
		return "<no Switch>"
	}
	if v.sw.Spec.Paused {
		// The manager starts no new write to a paused switch.
		return dash(string(v.sw.Status.State)) + ",Paused"
	}
	return dash(string(v.sw.Status.State))
}

func (v *switchView) delivery() string {
	if v.sw == nil {
		return "-"
	}
	if v.sw.Spec.ConfigDelivery == "" {
		return string(api.ConfigDeliveryPush)
	}
	return string(v.sw.Spec.ConfigDelivery)
}

func (v *switchView) connected() string {
	if v.sw == nil {
		return "-"
	}
	c := meta.FindStatusCondition(v.sw.Status.Conditions, api.SwitchConditionSwitchletConnected)
	if c == nil {
		return "-"
	}
	if c.Status == metav1.ConditionTrue {
		return "True"
	}
	return fmt.Sprintf("%s (%s)", c.Status, c.Reason)
}

func (v *switchView) configGeneration() string {
	if v.config == nil {
		return "-"
	}
	return fmt.Sprint(v.config.Generation)
}

func (v *switchView) applied() string {
	if v.config == nil {
		return "-"
	}
	return fmt.Sprint(v.config.Status.AppliedGeneration)
}

func (v *switchView) failed() string {
	if v.config == nil || v.config.Status.FailedGeneration == 0 {
		return "-"
	}
	return fmt.Sprint(v.config.Status.FailedGeneration)
}

func (v *switchView) configured() string {
	if v.config == nil {
		return "-"
	}
	c := meta.FindStatusCondition(v.config.Status.Conditions, api.SwitchConfigConditionConfigured)
	if c == nil {
		return "Unknown"
	}
	if c.Reason == "" {
		return string(c.Status)
	}
	return fmt.Sprintf("%s (%s)", c.Status, c.Reason)
}

func (v *switchView) lastCommand() string {
	if v.command == nil {
		return "-"
	}
	if r := v.command.Spec.Request; r != nil && !finished(v.command, r.ID) {
		return fmt.Sprintf("%s %s", r.Command, phaseOf(v.command, r.ID))
	}
	if st := v.command.Status; st.RequestID != "" {
		if v.command.Spec.Request == nil && !api.SwitchCommandTerminal(st.Phase) && abandonedID(v.command) == st.RequestID {
			// A claim: anyone who may write the SwitchCommand can write
			// the annotation.
			return fmt.Sprintf("%s %s (marked abandoned by annotation)", st.Command, st.Phase)
		}
		return fmt.Sprintf("%s %s", st.Command, st.Phase)
	}
	return "-"
}
