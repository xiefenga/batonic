package platform

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// ReviewInputs holds space-separated fingerprints of owner-supplied evidence.
// Only the adapter verifies authorship. Never persist comment text.
type ReviewInputs string

// AddOwnerComment accepts an explicit, revision-bound result with nonempty detail.
func (in *ReviewInputs) AddOwnerComment(head, body string) {
	fields := strings.Fields(body)
	if len(fields) < 3 || fields[0] != "batonic-evidence" || fields[1] != head {
		return
	}
	digest := sha256.Sum256([]byte(strings.Join(fields[2:], " ")))
	in.Merge(ReviewInputs(fmt.Sprintf("%x", digest)))
}

// Merge reports whether the observation includes previously unseen content.
// Losing and later seeing the same comment cannot buy another turn.
func (in *ReviewInputs) Merge(observed ReviewInputs) bool {
	changed := false
	for _, key := range strings.Fields(string(observed)) {
		if !strings.Contains(" "+string(*in)+" ", " "+key+" ") {
			*in = ReviewInputs(strings.TrimSpace(string(*in) + " " + key))
			changed = true
		}
	}
	return changed
}
