package main

import (
	"log/slog"
	"strings"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// inventory is the `startup_inventory` record: one INFO
// record written after the bind and before the first request is served. It holds
// no secret value, no key material and no token-derived field.
//
// The alias table, the Ollama base, the two intervals and the static egress
// classification fill it; the overlay-based egress refinement comes from the
// startup overlay read.
type inventory struct {
	Version  string
	BindAddr string
	// BindLoopback is whether the bound address is a loopback address.
	BindLoopback    bool
	ExposureWarning bool
	// UpstreamsEnabled, NativeKinds and AuthModesAccepted render as comma lists.
	UpstreamsEnabled   []string
	AliasFile          string
	AliasCount         int
	NativeKinds        []string
	AuthModesAccepted  []string
	Mode2OffReason     string
	CommitDeadlineSecs int
	PingIntervalSecs   int
	// CodexStore is the store path, or "disabled".
	CodexStore string
	// OllamaBase is host:port only.
	OllamaBase string
	Egress     egressCounts
}

// egressCounts is the `egress_counts` group: five fixed integer keys, always
// present, zero when empty. A failed overlay fetch counts the alias as
// unknown; the ChatGPT route counts as openai.
type egressCounts struct {
	Local, OllamaRemoteHost, OllamaCloud, OpenAI, Unknown int
}

// attrs renders the record's fields in their fixed order.
func (i inventory) attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("version", i.Version),
		slog.String("bind_addr", i.BindAddr),
		slog.Bool("bind_loopback", i.BindLoopback),
		slog.Bool("exposure_warning", i.ExposureWarning),
		slog.String("upstreams_enabled", strings.Join(i.UpstreamsEnabled, ",")),
		slog.String("alias_file", i.AliasFile),
		slog.Int("alias_count", i.AliasCount),
		slog.String("native_kinds", strings.Join(i.NativeKinds, ",")),
		slog.String("auth_modes_accepted", strings.Join(i.AuthModesAccepted, ",")),
		slog.String("mode2_off_reason", i.Mode2OffReason),
		slog.Int("commit_deadline_s", i.CommitDeadlineSecs),
		slog.Int("ping_interval_s", i.PingIntervalSecs),
		slog.String("codex_store", i.CodexStore),
		slog.String("ollama_base", i.OllamaBase),
		slog.Group("egress_counts",
			slog.Int("local", i.Egress.Local),
			slog.Int("ollama_remote_host", i.Egress.OllamaRemoteHost),
			slog.Int("ollama_cloud", i.Egress.OllamaCloud),
			slog.Int("openai", i.Egress.OpenAI),
			slog.Int("unknown", i.Egress.Unknown),
		),
	}
}

// inventoryFor fills the record from the startup plan: the alias table (file,
// count, enabled and native kinds), the Ollama base as host:port only, the stream
// intervals and the egress counts. The upstreams listed are the kinds the table
// routes to; whether each has an adapter built in this process is the server's
// concern. `codex_store` is the login store's location when the table enables ChatGPT and
// "disabled" otherwise (the store is never opened then).
func inventoryFor(plan startupPlan, boundAddr string) inventory {
	inv := inventory{
		Version:            version,
		BindAddr:           boundAddr,
		BindLoopback:       plan.exposure.Loopback,
		ExposureWarning:    plan.exposure.Warn,
		AuthModesAccepted:  plan.exposure.AuthModesAccepted(),
		Mode2OffReason:     string(plan.exposure.Mode2OffReason),
		CommitDeadlineSecs: int(plan.commitDeadline / time.Second),
		PingIntervalSecs:   int(plan.pingInterval / time.Second),
		CodexStore:         "disabled",
	}
	if plan.table != nil {
		inv.AliasFile = plan.table.Path
		inv.AliasCount = len(plan.table.Aliases)
		inv.UpstreamsEnabled = kindNames(plan.table.EnabledKinds())
		inv.NativeKinds = kindNames(plan.table.NativeKinds())
		for _, a := range plan.table.Aliases {
			inv.Egress.add(plan.egressFor(a.Kind, a.Model))
		}
	}
	if kindEnabled(plan.table, upstream.KindOllama) {
		inv.OllamaBase = plan.ollamaBase.HostPort()
	}
	if kindEnabled(plan.table, upstream.KindChatGPT) && plan.codex != nil && plan.codex.path != "" {
		inv.CodexStore = plan.codex.path
	}
	return inv
}

// kindNames renders kinds as their wire names, in the order given.
func kindNames(kinds []upstream.Kind) []string {
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, k.String())
	}
	return out
}

// add counts one alias under its egress class.
func (c *egressCounts) add(e upstream.Egress) {
	switch e {
	case upstream.EgressLocal:
		c.Local++
	case upstream.EgressOllamaRemoteHost:
		c.OllamaRemoteHost++
	case upstream.EgressOllamaCloud:
		c.OllamaCloud++
	case upstream.EgressOpenAI:
		c.OpenAI++
	default:
		c.Unknown++
	}
}

// logEgressWarnings writes one `warn_egress` record per alias whose egress class
// is not local, after the inventory line. The fields are the
// validated alias name and the class; nothing else.
func logEgressWarnings(logger *slog.Logger, plan startupPlan) {
	if plan.table == nil {
		return
	}
	for _, a := range plan.table.Aliases {
		if e := plan.egressFor(a.Kind, a.Model); e != upstream.EgressLocal {
			logEvent(logger, slog.LevelWarn, observability.EventWarnEgress,
				slog.String("alias", a.Name), slog.String("egress", string(e)))
		}
	}
}

// logStartupInventory writes the inventory record.
func logStartupInventory(logger *slog.Logger, inv inventory) {
	logEvent(logger, slog.LevelInfo, observability.EventStartupInventory, inv.attrs()...)
}
