// Package platform defines the repository facts consumed by foreground polling.
package platform

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// EvidenceDigest binds native evidence without storing provider payloads.
func EvidenceDigest(facts ...any) string {
	data, err := json.Marshal(facts)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Issue contains observed platform facts.
type Issue struct {
	ID, Number  int64
	BlockedBy   int // Provider-reported lower bound when available.
	UpdatedAt   time.Time
	Eligible    bool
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
	Failures string
	// Progress counts successful and eligible units only on complete pending snapshots.
	Passed, Total int
	HasFailure    bool
	HeadSHA       string
	// State is pending, empty, absent, passed, failed or infrastructure.
	State string
}

// Revision contains observed platform facts.
type Revision struct {
	Findings            string
	IssueTitle          string
	ReviewObserved      bool
	HeadSHA, BaseSHA    string
	TargetSHA           string // Live GitHub target tip, independent of the recorded PR base.
	Verdict, IssueState string
	MergedByType        string
	Merged, Closed      bool
	OpenThreads         int
	Conflict            bool
}
