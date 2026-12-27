package credential

import (
	"bytes"
	"crypto/rand"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func testKey() Key {
	return Key{Host: "github.com", OwnerID: 1, AppID: 2, Role: "Coder"}
}

func TestIsolation(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	key := testKey()
	if key.Reference() != "github.com/1/2/Coder" {
		t.Fatal("unexpected key reference")
	}
	if err := key.Set([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := key.Set([]byte("new")); err != nil {
		t.Fatal(err)
	}
	for _, other := range []Key{
		{Host: "github.com", OwnerID: 1, AppID: 2, Role: "Reviewer"},
		{Host: "github.com", OwnerID: 8, AppID: 2, Role: "Coder"},
		{Host: "github.com", OwnerID: 1, AppID: 9, Role: "Coder"},
	} {
		if v, err := other.Get(); !errors.Is(err, ErrNotFound) || v != nil {
			t.Fatal("read another binding's key")
		}
		if err := other.Delete(); !errors.Is(err, ErrNotFound) {
			t.Fatal("deleted another binding's key")
		}
	}
	if v, err := key.Get(); err != nil || string(v) != "new" {
		t.Fatal("key replacement failed")
	}
	if err := key.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := key.Get(); !errors.Is(err, ErrNotFound) {
		t.Fatal("expected absent key")
	}
}

func TestInvalidKey(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	for _, k := range []Key{
		{},
		{Host: "other.test", OwnerID: 1, AppID: 2, Role: "Coder"},
		{Host: "github.com", OwnerID: 0, AppID: 2, Role: "Coder"},
		{Host: "github.com", OwnerID: 1, AppID: -1, Role: "Coder"},
		{Host: "github.com", OwnerID: 1, AppID: 2, Role: "Personal"},
	} {
		_, err := k.Get()
		if k.Reference() != "" || err == nil || k.Set([]byte("value")) == nil || k.Delete() == nil {
			t.Fatal("invalid key identity accepted")
		}
	}
	k := testKey()
	if k.Set(nil) == nil || k.Set([]byte("\n ")) == nil {
		t.Fatal("stored empty value")
	}
	if err := keyring.Set(service, k.Reference(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Get(); err == nil {
		t.Fatal("accepted empty stored value")
	}
}

func TestStoreErrors(t *testing.T) {
	keyring.MockInitWithError(errors.New("injected-secret"))
	t.Cleanup(keyring.MockRestore)
	k := testKey()
	value, readErr := k.Get()
	if value != nil {
		t.Fatal("returned data from unavailable keyring")
	}
	for _, err := range []error{readErr, k.Set([]byte("injected-secret")), k.Delete()} {
		if err == nil || strings.Contains(err.Error(), "injected-secret") || !strings.Contains(err.Error(), "unlock") {
			t.Fatal("expected a redacted, actionable failure")
		}
	}
	if err := storeError(keyring.ErrSetDataTooBig); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatal("expected size guidance")
	}
}

func TestNativeKeyring(t *testing.T) {
	if os.Getenv("BATONIC_TEST_KEYRING") != "1" {
		t.Skip("requires an unlocked system credential store")
	}
	key := testKey()
	id, err := rand.Int(rand.Reader, big.NewInt(1<<61))
	if err != nil {
		t.Fatal(err)
	}
	key.AppID = (1 << 61) + id.Int64()
	if _, err := key.Get(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected a fresh credential account: %v", err)
	}
	payload := bytes.Repeat([]byte("synthetic-key-line\n"), 90)
	if err := key.Set(payload); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := key.Delete(); err != nil {
			t.Errorf("remove test credential %s: %v", key.Reference(), err)
		}
	})
	if v, err := key.Get(); err != nil || !bytes.Equal(v, payload) {
		t.Fatalf("native round trip failed: %v", err)
	}
}
