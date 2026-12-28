package credential

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zalando/go-keyring"
)

// GitLabToken identifies one version of a project bot credential.
type GitLabToken struct {
	Host                      string
	AllowHTTP                 bool
	ProjectID, OwnerID, BotID int64
	Role, Version             string
}

// Reference returns a non-secret system credential account.
func (k GitLabToken) Reference() string {
	scheme := "https://"
	if k.AllowHTTP {
		scheme = "http://"
	}
	if !strings.HasPrefix(k.Host, scheme) || k.ProjectID <= 0 || k.OwnerID <= 0 || k.BotID <= 0 || k.Version == "" || strings.ContainsAny(k.Version, "/\r\n") || (k.Role != "Coder" && k.Role != "Reviewer") {
		return ""
	}
	return fmt.Sprintf("gitlab/%s/%d/%d/%s/%d/%s", k.Host, k.ProjectID, k.OwnerID, k.Role, k.BotID, k.Version)
}

// Set stages a verified token in the system keyring.
func (k GitLabToken) Set(token string) error {
	if k.Reference() == "" || token == "" || strings.ContainsAny(token, " \r\n\t\x00") || keyring.Set(service, k.Reference(), token) != nil {
		return errors.New("check GitLab token and unlock the system credential store")
	}
	return nil
}

// Get retrieves only the bound role's token.
func (k GitLabToken) Get() (string, error) {
	if k.Reference() != "" {
		token, err := keyring.Get(service, k.Reference())
		if err == nil && token != "" {
			return token, nil
		}
	}
	return "", errors.New("unlock the system credential store or register GitLab tokens again")
}

// Delete retires a single credential version.
func (k GitLabToken) Delete() error {
	if k.Reference() == "" || keyring.Delete(service, k.Reference()) != nil {
		return errors.New("cannot remove GitLab token from the system credential store")
	}
	return nil
}
