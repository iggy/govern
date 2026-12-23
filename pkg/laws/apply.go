package laws

import (
	"fmt"
	"strings"

	"github.com/hmdsefi/gograph"
	"github.com/rs/zerolog/log"
)

// Status is the outcome of a single law in an apply.
type Status string

// Possible law statuses.
const (
	StatusOK      Status = "ok"      // already in the desired state
	StatusChanged Status = "changed" // changed (or, when pretending, would change)
	StatusFailed  Status = "failed"  // Ensure returned an error
	StatusSkipped Status = "skipped" // not run because a dependency failed or was skipped
)

// LawResult is the outcome of one law in an apply.
type LawResult struct {
	ID      string `json:"id"` // group::type::name
	Status  Status `json:"status"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Report is the outcome of applying (or pretending to apply) a set of laws.
type Report struct {
	Pretend bool        `json:"pretend"`
	Results []LawResult `json:"results"`
}

// Count returns how many laws ended with the given status.
func (r Report) Count(s Status) int {
	n := 0
	for _, res := range r.Results {
		if res.Status == s {
			n++
		}
	}
	return n
}

// Failed reports whether any law failed or was skipped.
func (r Report) Failed() bool {
	return r.Count(StatusFailed) > 0 || r.Count(StatusSkipped) > 0
}

// Summary returns a one-line tally, e.g. "2 changed, 40 ok, 1 failed, 3 skipped".
func (r Report) Summary() string {
	changedWord := "changed"
	if r.Pretend {
		changedWord = "would change"
	}
	return fmt.Sprintf("%d %s, %d ok, %d failed, %d skipped",
		r.Count(StatusChanged), changedWord, r.Count(StatusOK), r.Count(StatusFailed), r.Count(StatusSkipped))
}

// Apply ensures each law in dependency order (as returned by ParseFiles).
// When a law fails, every law that depends on it — directly or transitively —
// is skipped rather than run against a half-configured system. Independent
// laws still run. With pretend, nothing on the system is changed.
func Apply(sorted []*gograph.Vertex[*LawNode], pretend bool) Report {
	report := Report{Pretend: pretend}
	// blockedBy maps a law to the failed/skipped law that blocks it. Keyed by
	// label: Vertex.Neighbors returns copies, so vertex pointers don't match.
	blockedBy := map[*LawNode]string{}

	for _, v := range sorted {
		node := v.Label()
		if _, isRoot := node.Law.(*Root); isRoot {
			continue
		}
		id := node.ID()
		res := LawResult{ID: id}

		if blocker, blocked := blockedBy[node]; blocked {
			res.Status = StatusSkipped
			res.Message = "dependency " + blocker + " did not succeed"
		} else {
			r, err := ensure(node.Law, pretend)
			res.Message = r.Message
			switch {
			case err != nil:
				res.Status = StatusFailed
				res.Error = err.Error()
			case r.Changed:
				res.Status = StatusChanged
			default:
				res.Status = StatusOK
			}
		}

		if res.Status == StatusFailed || res.Status == StatusSkipped {
			for _, n := range v.Neighbors() {
				if _, already := blockedBy[n.Label()]; !already {
					blockedBy[n.Label()] = id
				}
			}
		}
		logResult(res, pretend)
		report.Results = append(report.Results, res)
	}
	return report
}

// ensure calls Ensure, converting a panic in law code into an error so one
// bad law can't take down a long-running process.
func ensure(l Law, pretend bool) (r Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return l.Ensure(pretend)
}

func logResult(res LawResult, pretend bool) {
	ev := log.Info()
	switch res.Status {
	case StatusOK:
		ev = log.Debug()
	case StatusFailed:
		ev = log.Error().Str("error", res.Error)
	case StatusSkipped:
		ev = log.Warn()
	}
	msg := res.Message
	if msg == "" {
		msg = strings.ToUpper(string(res.Status[:1])) + string(res.Status[1:])
	}
	ev.Str("law", res.ID).Str("status", string(res.Status)).Bool("pretend", pretend).Msg(msg)
}
