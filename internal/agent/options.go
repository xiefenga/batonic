package agent

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"

	acp "github.com/coder/acp-go-sdk"
)

// ErrOptions blocks execution when effective session settings cannot be verified.
var ErrOptions = errors.New("ACP settings conflict or cannot be verified; check the session and global options")

type settings struct {
	Options []acp.SessionConfigOption `json:"configOptions"`
	Modes   *acp.SessionModeState     `json:"modes"`
}

// current captures opaque per-agent values. A mode name is not a portable
// permission level, so do not translate or rank these values.
func (config settings) current() (map[string]string, error) {
	values := make(map[string]string)
	for _, opt := range config.Options {
		var key, value string
		switch {
		case opt.Select != nil:
			key, value = string(opt.Select.Id), string(opt.Select.CurrentValue)
		case opt.Boolean != nil:
			key, value = string(opt.Boolean.Id), strconv.FormatBool(opt.Boolean.CurrentValue)
		}
		if _, duplicate := values[key]; duplicate || key == "" || value == "" {
			return nil, ErrOptions
		}
		values[key] = value
	}
	if config.Modes != nil {
		mode := string(config.Modes.CurrentModeId)
		if mode == "" || (values["mode"] != "" && values["mode"] != mode) {
			return nil, ErrOptions
		}
		values["mode"] = mode
	}
	return values, nil
}

func (config settings) request(id, key, value string) (any, error) {
	for _, opt := range config.Options {
		if b := opt.Boolean; b != nil && string(b.Id) == key && (value == "true" || value == "false") {
			return acp.SetSessionConfigOptionBoolean{SessionId: acp.SessionId(id), ConfigId: b.Id, Value: value == "true", Type: "boolean"}, nil
		}
		v := opt.Select
		if v == nil || string(v.Id) != key {
			continue
		}
		match := func(o acp.SessionConfigSelectOption) bool { return string(o.Value) == value }
		allowed := v.Options.Ungrouped != nil && slices.ContainsFunc(*v.Options.Ungrouped, match)
		if v.Options.Grouped != nil {
			for _, g := range *v.Options.Grouped {
				allowed = allowed || slices.ContainsFunc(g.Options, match)
			}
		}
		if allowed {
			return acp.SetSessionConfigOptionValueId{SessionId: acp.SessionId(id), ConfigId: v.Id, Value: acp.SessionConfigValueId(value)}, nil
		}
	}
	return nil, ErrOptions
}

func (s *Server) configure(ctx context.Context, id string, config settings, saved *Reference) (map[string]string, error) {
	values, err := config.current()
	if err != nil {
		return nil, err
	}
	// Restoration verifies both the prior snapshot and current restrictions.
	// Never mutate a restored session to resolve a conflict.
	if saved != nil && !maps.Equal(values, saved.Options) {
		return nil, ErrOptions
	}
	for _, key := range slices.Sorted(maps.Keys(s.options)) {
		value := s.options[key]
		request, err := config.request(id, key, value)
		if err != nil {
			return nil, err
		}
		if values[key] == value {
			continue
		}
		if saved != nil {
			return nil, ErrOptions
		}
		next, err := acp.SendRequest[settings](s.conn, ctx, acp.AgentMethodSessionSetConfigOption, request)
		if err != nil {
			return nil, ErrOptions
		}
		values, err = next.current()
		if err != nil || values[key] != value {
			return nil, ErrOptions
		}
		config = next
	}
	for k, v := range s.options {
		if values[k] != v {
			return nil, ErrOptions
		}
	}
	return values, nil
}
