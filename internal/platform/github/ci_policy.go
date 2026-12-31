package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

type requirement struct {
	name string
	app  int64
}

type ciPolicy struct {
	required map[requirement]bool
	result   *CI
	notes    []string
}

type ruleCheck struct {
	Context     string
	Integration *int64 `json:"integration_id"`
	App         *int64 `json:"app_id"`
}

func (p *ciPolicy) add(c ruleCheck, app *int64) error {
	key := requirement{name: c.Context}
	if app != nil {
		key.app = *app
	}
	if strings.TrimSpace(key.name) == "" || key.app < 0 {
		return errors.New("invalid required check")
	}
	p.required[key] = false
	return nil
}

// Branch protection and active rulesets are independent. Read both again
// even on the same head, since a policy edit need not create a commit.
func (s *TokenSource) readPolicy(ctx context.Context, base, target string, p *ciPolicy) error {
	if target == "" || target == "." || target == ".." {
		return errors.New("missing CI target")
	}
	var branch struct {
		Name       string
		Protected  *bool
		Protection struct {
			Enabled  *bool
			Required struct {
				Level    string `json:"enforcement_level"`
				Contexts []string
				Checks   []ruleCheck
			} `json:"required_status_checks"`
		}
	}
	ref := url.PathEscape(target)
	if err := s.read(ctx, http.MethodGet, base+"/branches/"+ref, nil, &branch, nil); err != nil {
		return err
	}
	classic := branch.Protection.Required
	if branch.Name != target || branch.Protected == nil || branch.Protection.Enabled == nil || classic.Contexts == nil || classic.Checks == nil {
		return errors.New("incomplete branch protection")
	}
	switch classic.Level {
	case "off":
		if len(classic.Contexts)+len(classic.Checks) > 0 {
			return errors.New("inconsistent branch protection")
		}
	case "everyone", "non_admins":
		if len(classic.Checks) == 0 {
			return errors.New("missing protected contexts")
		}
	default:
		return errors.New("unknown branch protection")
	}
	names := map[string]bool{}
	for _, c := range classic.Checks {
		if err := p.add(c, c.App); err != nil {
			return err
		}
		names[c.Context] = true
	}
	for _, name := range classic.Contexts {
		if !names[name] {
			return errors.New("missing context provider")
		}
	}
	var rules []struct {
		Type       string
		Parameters struct {
			Checks []ruleCheck `json:"required_status_checks"`
		}
	}
	var headers http.Header
	if err := s.read(ctx, http.MethodGet, base+"/rules/branches/"+ref+"?per_page=100&page=1", nil, &rules, &headers); err != nil {
		return err
	}
	if rules == nil || headers.Get("Link") != "" || len(rules) >= 100 || *branch.Protected && !*branch.Protection.Enabled && len(rules) == 0 {
		return errors.New("incomplete target rules")
	}
	for _, rule := range rules {
		switch rule.Type {
		case "", "workflows":
			return errors.New("unverifiable target rule")
		case "required_status_checks":
			if len(rule.Parameters.Checks) == 0 {
				return errors.New("missing ruleset contexts")
			}
			for _, c := range rule.Parameters.Checks {
				if err := p.add(c, c.Integration); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (p *ciPolicy) record(name string, app, id int64, conclusion string) string {
	class := "optional"
	if p.required == nil || conclusion == "cancelled" && len(p.required) == 0 {
		class = "unknown"
	} else if app == 0 {
		// Commit statuses are case-insensitive and cannot prove an App identity.
		for key := range p.required {
			if key.app == 0 && strings.EqualFold(key.name, name) {
				class = "required"
				p.required[key] = true
			}
		}
	} else {
		for _, key := range []requirement{{name, 0}, {name, app}} {
			if _, ok := p.required[key]; ok {
				class = "required"
				p.required[key] = true
			}
		}
	}
	p.result.Checks = append(p.result.Checks, platform.CICheck{Name: name, ProviderID: app, ID: id, Requirement: class, Conclusion: conclusion})
	return class
}

func (p *ciPolicy) check(c checkRun, state ciOutcome, verified bool) ciOutcome {
	name, app := c.Name, c.App.ID
	class := p.record(name, app, c.ID, c.Conclusion)
	if c.Conclusion == "cancelled" {
		effect := "blocks CI"
		if class == "optional" && verified && c.Status == "completed" {
			effect = "ignored"
			state = ciEmpty
		}
		p.notes = append(p.notes, fmt.Sprintf("%q (app %d) cancelled, %s, %s", name, app, class, effect))
	}
	if class == "required" && state == ciEmpty {
		p.notes = append(p.notes, fmt.Sprintf("%q required, no passing result", name))
		return ciInfrastructure
	}
	return state
}

func (p *ciPolicy) finish(state ciOutcome) ciOutcome {
	if p.required == nil {
		p.notes = append(p.notes, "target check requirements unknown, CI blocked")
		state = ciInfrastructure
	}
	for key, seen := range p.required {
		if !seen {
			p.result.Checks = append(p.result.Checks, platform.CICheck{Name: key.name, ProviderID: key.app, Requirement: "required", Conclusion: "missing"})
			p.notes = append(p.notes, fmt.Sprintf("%q (app %d) required, missing", key.name, key.app))
			if state < ciPending {
				state = ciInfrastructure
			}
		}
	}
	sort.Strings(p.notes)
	p.result.Detail = strings.Join(p.notes, ", ")
	return state
}
