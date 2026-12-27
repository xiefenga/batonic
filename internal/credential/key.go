// Package credential stores Batonic secrets in the current user's system keyring.
package credential

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/zalando/go-keyring"
)

const service = "Batonic"

// ErrNotFound indicates that no credential exists for the requested binding.
var ErrNotFound = errors.New("GitHub App key not found; register the App or import its key")

// Key identifies a developer-owned GitHub App key. Multiple installations
// of the same App share a key but have independent installation tokens.
type Key struct {
	Host           string
	OwnerID, AppID int64
	Role           string
}

// Reference returns the non-secret account identifier for a verified
// registration, or an empty string for an invalid identity.
func (k Key) Reference() string {
	if k.Host != "github.com" || k.OwnerID <= 0 || k.AppID <= 0 || (k.Role != "Coder" && k.Role != "Reviewer") {
		return ""
	}
	return fmt.Sprintf("%s/%d/%d/%s", k.Host, k.OwnerID, k.AppID, k.Role)
}

// Set creates or replaces the key in the system credential store.
func (k Key) Set(data []byte) error {
	account := k.Reference()
	if account == "" {
		return errors.New("cannot store a key without a valid GitHub App identity")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("cannot store an empty GitHub App key")
	}
	return storeError(keyring.Set(service, account, string(data)))
}

// Get returns the key for this exact binding. There is no file fallback.
func (k Key) Get() ([]byte, error) {
	account := k.Reference()
	if account == "" {
		return nil, errors.New("cannot read a key without a valid GitHub App identity")
	}
	value, err := keyring.Get(service, account)
	if err != nil {
		return nil, storeError(err)
	}
	if strings.TrimSpace(value) == "" {
		return nil, errors.New("stored GitHub App key is empty; import a replacement")
	}
	return []byte(value), nil
}

// Delete removes only the key belonging to this binding.
func (k Key) Delete() error {
	account := k.Reference()
	if account == "" {
		return errors.New("cannot delete a key without a valid GitHub App identity")
	}
	return storeError(keyring.Delete(service, account))
}

// Native failures may include the original command or secret.
func storeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, keyring.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, keyring.ErrSetDataTooBig):
		return errors.New("GitHub App key exceeds the size limit of the system credential store")
	default:
		return errors.New("system credential store unavailable; check the user session and unlock the credential store")
	}
}
