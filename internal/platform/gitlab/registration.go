package gitlab

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Project identifies the expected GitLab origin, namespace path and human owner.
type Project struct {
	Personal                       bool `json:",omitempty"`
	Host, Repository, Owner, CAPEM string
	AllowAdvertisedOriginMismatch  bool
	AllowHTTP                      bool
}

// ValidOrigin requires a canonical origin. Reject legacy numeric addresses
// that Git and Go could resolve differently (octal, hex or shortened IPv4).
func (p Project) ValidOrigin() bool {
	scheme := "https"
	if p.AllowHTTP {
		if p.CAPEM != "" {
			return false
		}
		scheme = "http"
	}
	authority, ok := strings.CutPrefix(p.Host, scheme+"://")
	if !ok {
		return false
	}
	if strings.HasPrefix(authority, "[") {
		// Compare the canonical spelling so Git and REST bind the same
		// address. A missing port stays distinct from an explicit default.
		endpoint := authority
		if strings.HasSuffix(endpoint, "]") {
			endpoint += ":443"
		}
		ap, err := netip.ParseAddrPort(endpoint)
		ip := ap.Addr()
		return err == nil && ip.Is6() && !ip.Is4In6() && ip.Zone() == "" && ap.Port() != 0 && ap.String() == endpoint
	}
	host, port, explicit := strings.Cut(authority, ":")
	if explicit {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return false
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Is4()
	}
	// Existing HTTPS registrations may use an absolute DNS name. Ignore
	// one root dot only for DNS validation, never for IP parsing or binding.
	if !p.AllowHTTP {
		host = strings.TrimSuffix(host, ".")
	}
	if host == "github.com" || len(host) > 253 {
		return false
	}
	label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	numeric := regexp.MustCompile(`^([0-9]+|0x[0-9a-f]+)$`)
	dns := false
	for part := range strings.SplitSeq(host, ".") {
		if !label.MatchString(part) {
			return false
		}
		if !numeric.MatchString(part) {
			dns = true
		}
	}
	return dns
}

// RepositoryPath checks an HTTPS remote without any transport exceptions.
func RepositoryPath(host, remote string) string {
	return (Project{Host: host}).RepositoryPath(remote)
}

// RepositoryPath accepts only credential-free remotes on the approved origin.
func (p Project) RepositoryPath(remote string) string {
	if !p.ValidOrigin() {
		return ""
	}
	host := p.Host
	path, ok := strings.CutPrefix(remote, host+"/")
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if !ok || !regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]*/)+[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`).MatchString(path) {
		return ""
	}
	return path
}

// ValidRepository checks the stored project path and its transport policy.
func (p Project) ValidRepository() bool {
	_, err := p.roots()
	return err == nil && p.Repository != "" && p.RepositoryPath(p.Host+"/"+p.Repository+".git") == p.Repository
}

// matchesCloneURL treats the advertised address as metadata only. Compare
// the raw spelling so URL decoding cannot hide separators or empty delimiters.
func (p Project) matchesCloneURL(raw string) bool {
	suffix := "/" + p.Repository + ".git"
	if raw == p.Host+suffix {
		return true
	}
	if !p.AllowAdvertisedOriginMismatch {
		return false
	}
	if origin, ok := strings.CutSuffix(raw, suffix); ok && strings.Contains(origin, "[") {
		advertised := Project{Host: origin, AllowHTTP: strings.HasPrefix(origin, "http://")}
		return advertised.ValidOrigin()
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		raw != u.Scheme+"://"+u.Host+suffix || !regexp.MustCompile(`^[a-zA-Z0-9_-]+([.][a-zA-Z0-9_-]+)*(:[0-9]+)?$`).MatchString(u.Host) {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0 && strconv.FormatUint(n, 10) == port
	}
	return true
}

// Bot contains the project access token user's public identity and Git email.
type Bot struct {
	ID                    int64
	Username, Name, Email string
}

// Binding pins the numeric identities observed by one role.
type Binding struct {
	Project
	ProjectID, OwnerID int64
	Role               string
	Bot                Bot
}

type account struct {
	ID                           int64 `json:"id"`
	Username, Name, Email, State string
	Bot                          *bool
}

type projectInfo struct {
	ID          int64
	Path        string `json:"path_with_namespace"`
	URL         string `json:"http_url_to_repo"`
	Branch      string `json:"default_branch"`
	Archived    bool
	MR          string `json:"merge_requests_access_level"`
	Permissions struct {
		Group struct {
			Access int `json:"access_level"`
		} `json:"group_access"`
		Project struct {
			Access int `json:"access_level"`
		} `json:"project_access"`
	}
}

// VerificationError contains fixed guidance safe to show during registration.
type VerificationError struct{ message string }

func (e *VerificationError) Error() string { return e.message }

func failure(message string) error { return &VerificationError{message} }

// Verify checks a role without performing remote writes. Errors never include
// response bodies, request URLs or transport errors.
func (p Project) Verify(ctx context.Context, role, token string) (Binding, []string, error) {
	if role == mergerRole {
		return Binding{}, nil, failure("Use the dedicated Merger client.")
	}
	client, err := p.client()
	if err != nil {
		return Binding{}, nil, err
	}
	return p.verify(ctx, client, role, token)
}

func (p Project) client() (*http.Client, error) {
	roots, err := p.roots()
	if err != nil {
		return nil, err
	}
	c := &http.Client{Timeout: 15 * time.Second, CheckRedirect: refuseRedirect}
	// Never send cleartext credentials through an ambient HTTP proxy.
	if p.AllowHTTP {
		c.Transport = &http.Transport{DisableKeepAlives: true}
	}
	if roots != nil {
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
	}
	return c, nil
}

func (p Project) authenticate(req *http.Request, token string) {
	req.Header.Del("Private-Token")
	if p.Personal {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("Private-Token", token)
	}
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (p Project) verify(ctx context.Context, client *http.Client, role, token string) (Binding, []string, error) {
	c := *client
	c.CheckRedirect = refuseRedirect
	get := func(path string, out any) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Host+"/api/v4/"+path, nil)
		if err != nil {
			return false
		}
		p.authenticate(req, token)
		res, err := c.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return false
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return err == nil && json.Unmarshal(data, out) == nil
	}
	return p.verifyBinding(role, token, get)
}

func (p Project) verifyBinding(role, token string, get func(string, any) bool) (Binding, []string, error) {
	if !p.ValidRepository() ||
		(!p.Personal || p.Owner != "") && !regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`).MatchString(p.Owner) ||
		(role != "Coder" && role != "Reviewer" && role != mergerRole) || token == "" || strings.ContainsAny(token, " \t\r\n\x00") {
		return Binding{}, nil, failure("Check the GitLab origin and HTTP consent, project, username, role and token.")
	}
	var project projectInfo
	endpoint := "projects/" + url.PathEscape(p.Repository)
	if !get(endpoint, &project) || project.ID <= 0 || project.Path != p.Repository || !p.matchesCloneURL(project.URL) ||
		project.Branch == "" || project.Archived || project.MR == "disabled" {
		return Binding{}, nil, failure("Check the " + role + " project's remote, default branch and merge request settings.")
	}
	const developer = 30
	if p.Personal {
		var self account
		if role != "Coder" || max(project.Permissions.Group.Access, project.Permissions.Project.Access) < developer || !get("user", &self) || self.ID <= 0 || self.State != "active" || self.Bot != nil && *self.Bot || p.Owner != "" && p.Owner != self.Username || !regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`).MatchString(self.Username) || !regexp.MustCompile(`^[^@<>[:space:]]+@[^@<>[:space:]]+$`).MatchString(self.Email) || strings.Contains(self.Email, token) || strings.Contains(self.Username, token) {
			return Binding{}, nil, failure("Verify the active human glab login and Developer access on the trusted host.")
		}
		var humans []account
		if !get("users?username="+url.QueryEscape(self.Username)+"&humans=true", &humans) || len(humans) != 1 || humans[0].ID != self.ID || humans[0].Username != self.Username {
			return Binding{}, nil, failure("Verify the human glab account.")
		}
		p.Owner = self.Username
		return Binding{p, project.ID, self.ID, role, Bot{self.ID, self.Username, self.Username, self.Email}}, nil, nil
	}
	if project.Permissions.Project.Access != developer {
		return Binding{}, nil, failure("Grant the " + role + " project token the Developer role.")
	}
	var self account
	if !get("user", &self) || self.ID <= 0 || (self.Bot != nil && !*self.Bot) ||
		self.State != "active" || self.Name != p.Owner+" Batonic "+role ||
		!strings.HasPrefix(self.Username, fmt.Sprintf("project_%d_bot_", project.ID)) || !regexp.MustCompile(`^project_[0-9]+_bot_[a-zA-Z0-9]+$`).MatchString(self.Username) ||
		strings.Contains(self.Email, token) || strings.Contains(self.Username, token) ||
		!regexp.MustCompile(`^[^@<>[:space:]]+@[^@<>[:space:]]+$`).MatchString(self.Email) {
		return Binding{}, nil, failure("Check the active project bot and its display name '{username} Batonic " + role + "'.")
	}
	// The current-user endpoint can omit the bot flag. Confirm that the
	// project-specific login belongs to a non-human account independently.
	var bots []account
	if !get("users?username="+url.QueryEscape(self.Username)+"&exclude_humans=true", &bots) || len(bots) != 1 || bots[0].ID != self.ID || bots[0].Username != self.Username {
		return Binding{}, nil, failure("Verify the " + role + " token belongs to a project bot.")
	}
	var info struct {
		Active  bool
		Revoked bool
		UserID  int64 `json:"user_id"`
		Scopes  []string
	}
	scope := "read_repository"
	switch role {
	case mergerRole:
		scope = "api"
	case "Coder":
		scope = "write_repository"
	}
	if !get("personal_access_tokens/self", &info) || !info.Active || info.Revoked || info.UserID != self.ID ||
		role == mergerRole && len(info.Scopes) != 1 || !slices.Contains(info.Scopes, "api") || !slices.Contains(info.Scopes, scope) || role == "Reviewer" && slices.Contains(info.Scopes, "write_repository") {
		return Binding{}, nil, failure("Verify the " + role + " project token is active with api and " + scope + " scopes. Remove write_repository from Reviewer.")
	}
	var owners []account
	if !get("users?username="+url.QueryEscape(p.Owner)+"&humans=true", &owners) || len(owners) != 1 || owners[0].Username != p.Owner ||
		(owners[0].Bot != nil && *owners[0].Bot) || owners[0].State != "active" || owners[0].ID <= 0 || owners[0].ID == self.ID {
		return Binding{}, nil, failure("Verify the active human GitLab owner username.")
	}
	b := Binding{p, project.ID, owners[0].ID, role, Bot{self.ID, self.Username, self.Name, self.Email}}
	if role == mergerRole {
		return b, nil, nil
	}
	var branch struct {
		Protected bool
		Push      *bool `json:"can_push"`
		Merge     *bool `json:"developers_can_merge"`
	}
	var warnings []string
	if !get(endpoint+"/repository/branches/"+url.PathEscape(project.Branch), &branch) || !branch.Protected ||
		branch.Push == nil || *branch.Push || branch.Merge == nil || *branch.Merge {
		warnings = append(warnings, role+": cannot confirm default branch protection. Deny direct pushes and merges by both bots.")
	}
	return b, warnings, nil
}
