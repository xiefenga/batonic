package platform

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// ReviewInputs contains only space-separated owner comment fingerprints.
type ReviewInputs string

// Add binds a nonempty comment to its provider ID, ignoring timestamps.
func (inputs *ReviewInputs) Add(id, body string) {
	if body = strings.TrimSpace(body); body != "" {
		*inputs += ReviewInputs(fmt.Sprintf("%x ", sha256.Sum256([]byte(id+"\x00"+body))))
	}
}
