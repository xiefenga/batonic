// Package platform defines the repository facts consumed by foreground polling.
package platform

import "time"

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
	Checks []CICheck
	Detail string
	// Progress counts successful and eligible units only on complete pending snapshots.
	Passed, Total int
	HasFailure    bool
	HeadSHA       string
	// State is pending, empty, absent, passed, failed or infrastructure.
	State string
}

// CICheck identifies a current check or missing requirement. ProviderID zero means no specific app.
type CICheck struct {
	Name, Requirement, Conclusion string
	ProviderID, ID                int64
}

// Revision contains observed platform facts.
type Revision struct {
	IssueTitle          string
	ReviewObserved      bool
	OwnerInputs         ReviewInputs
	HeadSHA, BaseSHA    string
	TargetSHA           string // Live target tip, independent of the coding baseline.
	Verdict, IssueState string
	MergedByType        string
	Merged, Closed      bool
	OpenThreads         int
	Conflict            bool
	MergeUnknown        bool // Provider has not established whether the revision conflicts.
}
