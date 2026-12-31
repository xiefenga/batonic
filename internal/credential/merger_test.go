package credential

import (
	"testing"

	"github.com/zalando/go-keyring"
)

func TestMergerIsolation(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	k := Merger{Host: "github.com", RepositoryID: 11, OwnerID: 1, BotID: 2, Generation: "one"}
	if err := k.Set([]byte("private")); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"Coder", "Reviewer", "Merger"} {
		if data, err := (Key{Host: k.Host, OwnerID: 1, AppID: 2, Role: role}).Get(); err == nil || data != nil {
			t.Fatal("agent credential access")
		}
	}
	other := k
	other.RepositoryID++
	if _, err := other.Get(); err == nil {
		t.Fatal("cross project")
	}
	other = k
	other.Generation = "two"
	if _, err := other.Get(); err == nil {
		t.Fatal("cross generation")
	}
	if data, err := k.Get(); err != nil || string(data) != "private" {
		t.Fatal("lost key")
	}
	if err := k.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Get(); err == nil {
		t.Fatal("retired key")
	}
}
