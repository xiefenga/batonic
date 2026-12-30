package agent

import (
	"strings"
	"testing"
)

func TestFetchDiagnostics(t *testing.T) {
	const url = "fatal: unable to access 'https://private:secret@example.invalid/': "
	const http = url + "The requested URL returned error: "
	for _, tc := range []struct{ message, want string }{
		{http + "502", "transport"}, {http + "503", "transport"}, {url + "Could not resolve host: example.invalid", "transport"},
		{http + "401", "authentication"}, {"fatal: Authentication failed for 'secret'", "authentication"},
		{http + "403", "permission"}, {http + "404", "missing"}, {"fatal: couldn't find remote ref refs/heads/private", "missing"},
		{"fatal: cannot lock ref 'private'", "local"},
		{"remote: " + http + "503", "unknown"}, {http + "503\n" + http + "403", "unknown"}, {http + "503\n" + strings.Repeat(" ", 8192), "unknown"},
		{"TOKEN=secret", "unknown"}, {"", "unknown"},
	} {
		var d fetchDiagnostic
		_, _ = d.Write([]byte(tc.message))
		got := d.failure()
		if got.Category() != tc.want || got.Error() != "baseline fetch failed" {
			t.Errorf("expected %s, got %s", tc.want, got.Category())
		}
	}
}
