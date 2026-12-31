// Package platform defines the repository facts consumed by foreground polling.
package platform

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// EvidenceDigest binds a decision to JSON-compatible provider facts without retaining their content.
func EvidenceDigest(facts ...any) string {
	b, err := json.Marshal(facts)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Issue contains observed platform facts.
type Issue struct {
	ID, Number  int64
	BlockedBy   int // Provider-reported lower bound when available.
	UpdatedAt   time.Time
	Eligible    bool
	Incomplete  bool // Missing evidence cannot prove trigger revocation.
	SkipReason  string
	Title, Body string
}

// PullRequest contains observed platform facts.
type PullRequest struct {
	Number                  int64
	Branch, Target, HeadSHA string
}

// CI contains observed platform facts.
type CI struct {
	Evidence string
	// Progress counts successful and eligible units only on complete pending snapshots.
	Passed, Total int
	HasFailure    bool
	HeadSHA       string
	// State is pending, empty, absent, passed, failed or infrastructure.
	State string
}

// Revision contains observed platform facts.
type Revision struct {
	Evidence            string
	IssueTitle          string
	ReviewObserved      bool
	HeadSHA, BaseSHA    string
	TargetSHA           string // Live target tip, independent of the coding baseline.
	Verdict, IssueState string
	MergedByType        string
	Merged, Closed      bool
	OpenThreads         int
	Conflict            bool
	MergeUnknown        bool // Provider has not established whether the revision conflicts.
}
