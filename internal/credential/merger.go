package credential

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zalando/go-keyring"
)

// Merger identifies a project-specific daemon credential. Its namespace is
// independent of both agent roles, including during key rotation.
type Merger struct {
	Host                         string
	RepositoryID, OwnerID, BotID int64
	Generation                   string
}

func (k Merger) account() string {
	if k.Host == "" || k.RepositoryID <= 0 || k.OwnerID <= 0 || k.BotID <= 0 || k.Generation == "" || strings.ContainsAny(k.Generation, "/\r\n") {
		return ""
	}
	return fmt.Sprintf("merger/%s/%d/%d/%d/%s", k.Host, k.RepositoryID, k.OwnerID, k.BotID, k.Generation)
}

var errMerger = errors.New("check the dedicated Merger credential and unlock the system keyring")

// Set stages a verified key or project token in the system keyring.
func (k Merger) Set(secret []byte) error {
	if k.account() == "" || len(secret) == 0 || keyring.Set(service, k.account(), string(secret)) != nil {
		return errMerger
	}
	return nil
}

// Get reads exactly this generation, without an agent or personal fallback.
func (k Merger) Get() ([]byte, error) {
	if k.account() == "" {
		return nil, errMerger
	}
	s, err := keyring.Get(service, k.account())
	if err != nil || s == "" {
		return nil, errMerger
	}
	return []byte(s), nil
}

// Delete removes a retired generation.
func (k Merger) Delete() error {
	if k.account() == "" || keyring.Delete(service, k.account()) != nil {
		return errMerger
	}
	return nil
}
