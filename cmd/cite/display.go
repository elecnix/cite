package main

// Model display name (issue #246). A repository that points Cite at a private
// gateway can name its reviewer: what Cite posts then carries that name instead
// of the model id, and the job log masks the id and the endpoint. The run
// record, cost lookup and the calls themselves keep the real id. With no name
// set, nothing here changes anything.

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/gate"
	"github.com/elecnix/cite/internal/model"
)

const endpointPlaceholder = "the model endpoint"

// redaction is what a run keeps off its public surfaces. The zero value, a run
// with no display name, keeps nothing off them.
type redaction struct {
	name     string
	ids      []string
	hosts    []string // endpoint URLs and their host names
	replacer *strings.Replacer
}

// published is the process's redaction, installed by settings.apply.
var published redaction

func newRedaction(s *settings) redaction {
	name := strings.Join(strings.Fields(s.ModelDisplayName), " ")
	if name == "" {
		return redaction{}
	}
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
	var hosts []string
	for _, raw := range urls {
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
		hosts = append(hosts, raw)
		if u, err := url.Parse(raw); err == nil {
			hosts = append(hosts, u.Host, u.Hostname())
		}
	}
	r := redaction{name: name, ids: longestFirst(ids), hosts: longestFirst(hosts)}

	// At one position the replacer takes the earliest pair, so the longest
	// value goes first: an id never survives as the tail of a longer one.
	all := longestFirst(append(slices.Clone(r.ids), r.hosts...))
	var pairs []string
	for _, v := range all {
		to := endpointPlaceholder
		if slices.Contains(r.ids, v) {
			to = name
		}
		pairs = append(pairs, v, to)
	}
	r.replacer = strings.NewReplacer(pairs...)
	return r
}

// longestFirst returns the distinct non-empty values, longest first.
func longestFirst(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// maskJobLog asks the Actions runner to mask every private value in the job's
// later log lines. Cite's own log lines and the provider error text they carry
// go through this one step.
func (r redaction) maskJobLog() {
	if os.Getenv("GITHUB_ACTIONS") != "true" {
		return
	}
	escape := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	for _, v := range append(slices.Clone(r.ids), r.hosts...) {
		fmt.Printf("::add-mask::%s\n", escape.Replace(v))
	}
}

// text is s as Cite may post it.
func (r redaction) text(s string) string {
	if r.replacer == nil {
		return s
	}
	return r.replacer.Replace(s)
}

// record is a copy of rec as Cite may post it: the model under its display name,
// and no id or endpoint in any error the run collected.
func (r redaction) record(rec *model.RunRecord) *model.RunRecord {
	if r.name == "" || rec == nil {
		return rec
	}
	out := *rec
	// Not r.text: a run that set no model id still ran on a default one.
	out.Model = r.name
	out.VerdictReason = r.text(out.VerdictReason)
	out.ContextError = r.text(out.ContextError)
	out.Files = slices.Clone(rec.Files)
	for i := range out.Files {
		out.Files[i].Reason = r.text(out.Files[i].Reason)
	}
	return &out
}

// checkRunPayload renders the check run of a run as Cite may post it.
func checkRunPayload(rec *model.RunRecord, verdict model.Verdict, reason string) (title, summary string) {
	return gate.CheckRunPayload(published.record(rec), verdict, published.text(reason))
}
