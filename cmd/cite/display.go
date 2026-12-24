package main

// Model display name (issue #246). A repository that points Cite at a private
// gateway can name its reviewer. What Cite posts then carries that name instead
// of the model id, and no error text: an error from a provider or the network
// can spell the id, the endpoint or an address in ways no list of values
// covers, or cut one in half. The job log keeps the errors, with the configured
// ids and endpoints masked. The run record, cost lookup and the calls keep the
// real id. With no name set, nothing here changes anything.

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/gate"
	"github.com/elecnix/cite/internal/model"
)

// withheld stands for an error that is not posted.
const withheld = "the error is in the job log"

// redaction is what a run keeps off its public surfaces.
type redaction struct {
	name string // empty: nothing is kept off them
}

// published is the process's redaction, installed by settings.apply.
var published redaction

func newRedaction(s *settings) redaction {
	return redaction{name: strings.Join(strings.Fields(s.ModelDisplayName), " ")}
}

// privateValues lists every model id, endpoint and endpoint host the run can
// name, from its settings and from every place the configuration names one.
func privateValues(s *settings) []string {
	ids := append([]string{s.ModelID}, s.fallbackModelIDs()...)
	urls := []string{s.ModelBaseURL}
	if cfg := s.cfg(); cfg != nil {
		ids = append(ids, cfg.ModelID)
		ids = append(ids, cfg.FallbackModelIDs...)
		urls = append(urls, cfg.ModelBaseURL)
		refs := slices.Clone(cfg.Fallback)
		for _, spec := range cfg.Roles {
			refs = append(refs, spec.Model)
		}
		for _, ref := range refs {
			// A reference to a declared provider also names a bare id.
			if pn, id, qualified := config.SplitModelRef(ref); qualified && cfg.Providers[pn] != nil {
				ref = id
			}
			ids = append(ids, ref)
		}
		for _, p := range cfg.Providers {
			urls = append(urls, p.BaseURL)
			for _, m := range p.Models {
				ids = append(ids, m.ID)
			}
		}
	}
	values := ids
	for _, raw := range urls {
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
		values = append(values, raw)
		if u, err := url.Parse(raw); err == nil {
			values = append(values, u.Host, u.Hostname())
		}
	}
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// maskJobLog asks the Actions runner to mask every private value in the job's
// later log lines. It does nothing without a display name.
func maskJobLog(s *settings) {
	if newRedaction(s).name == "" || os.Getenv("GITHUB_ACTIONS") != "true" {
		return
	}
	escape := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	for _, v := range privateValues(s) {
		// Stderr: the runner reads both streams, and stdout may be a report file.
		fmt.Fprintf(os.Stderr, "::add-mask::%s\n", escape.Replace(v))
	}
}

// failure is the reason of a run that failed before the gate, as Cite may post
// it.
func (r redaction) failure(reason string) string {
	if r.name == "" {
		return reason
	}
	return withheld
}

// record is a copy of rec as Cite may post it: the model under its display name
// and no error text, with the gate's reason composed again without it.
func (r redaction) record(rec *model.RunRecord) *model.RunRecord {
	if r.name == "" || rec == nil {
		return rec
	}
	out := *rec
	out.Model = r.name
	if out.ContextError != "" {
		out.ContextError = withheld
	}
	out.Files = slices.Clone(rec.Files)
	detailed := false
	for i := range out.Files {
		detailed = detailed || out.Files[i].Detail != ""
		out.Files[i].Detail = ""
	}
	if detailed {
		if _, reason := gate.Decide(&out, nil, gate.Options{}); reason != out.VerdictReason {
			out.VerdictReason = reason + "; " + withheld
		}
	}
	return &out
}

// checkRunPayload renders the check run of a run as Cite may post it.
func checkRunPayload(rec *model.RunRecord, verdict model.Verdict, reason string) (title, summary string) {
	shown := published.record(rec)
	if shown != rec && shown != nil && reason == rec.VerdictReason {
		reason = shown.VerdictReason
	}
	return gate.CheckRunPayload(shown, verdict, reason)
}
