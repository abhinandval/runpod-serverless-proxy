package fleet

import (
	"fmt"
	"io"
	"strings"
)

// Print writes the plan for people to read. prune says whether leftover
// endpoints are going to be deleted.
func (p *Plan) Print(w io.Writer, prune bool) {
	if s := p.Secret; s != nil {
		switch s.Action {
		case Create:
			fmt.Fprintf(w, "+ secret %s: create, from fleet.hf_token\n", s.Name)
		case Update:
			fmt.Fprintf(w, "~ secret %s: replace the value, fleet.hf_token has changed\n", s.Name)
		default:
			fmt.Fprintf(w, "= secret %s: exists\n", s.Name)
		}
		note(w, s.Note)
	}
	for _, s := range p.Steps {
		endpoint := s.Name
		if s.EndpointID != "" {
			endpoint += " (" + s.EndpointID + ")"
		}
		switch s.Action {
		case Create:
			fmt.Fprintf(w, "+ %s: create endpoint %s\n", s.Unit, endpoint)
		case Update:
			fmt.Fprintf(w, "~ %s: update endpoint %s\n", s.Unit, endpoint)
		case Keep:
			fmt.Fprintf(w, "= %s: endpoint %s is up to date\n", s.Unit, endpoint)
		case Delete:
			fmt.Fprintf(w, "- %s: delete endpoint %s, its unit is not in the configuration%s\n", s.Unit, endpoint, unless(prune))
		case Forget:
			fmt.Fprintf(w, "- %s: forget endpoint %s, it and its unit are gone%s\n", s.Unit, endpoint, unless(prune))
		case Blocked:
			fmt.Fprintf(w, "! %s: %s\n", s.Unit, s.Problem)
		case Skip:
			fmt.Fprintf(w, "  %s: skipped, %s\n", s.Unit, strings.Join(s.Notes, "; "))
			continue
		}
		width := 0
		for _, c := range s.Changes {
			width = max(width, len(c.Field))
		}
		for _, c := range s.Changes {
			switch {
			case s.Action == Create:
				fmt.Fprintf(w, "    %-*s  %s\n", width, c.Field, c.New)
			case c.New == "":
				fmt.Fprintf(w, "    %-*s  %s -> (removed)\n", width, c.Field, c.Old)
			case c.Old == "":
				fmt.Fprintf(w, "    %-*s  (not set) -> %s\n", width, c.Field, c.New)
			default:
				fmt.Fprintf(w, "    %-*s  %s -> %s\n", width, c.Field, c.Old, c.New)
			}
		}
		for _, n := range s.Notes {
			note(w, n)
		}
	}
	for _, e := range p.Strangers {
		fmt.Fprintf(w, "  endpoint %s (%s) has our name prefix but is not in the database; it is left alone\n", e.Name, e.ID)
	}

	deletes := fmt.Sprintf("%d to delete", p.Count(Delete))
	if p.Count(Delete) > 0 && !prune {
		deletes += " with --prune"
	}
	fmt.Fprintf(w, "\n%d to create, %d to update, %s, %d up to date, %d blocked\n",
		p.Count(Create), p.Count(Update), deletes, p.Count(Keep), p.Count(Blocked))
}

func note(w io.Writer, text string) {
	if text != "" {
		fmt.Fprintf(w, "    note: %s\n", text)
	}
}

func unless(prune bool) string {
	if prune {
		return ""
	}
	return " (needs --prune)"
}
