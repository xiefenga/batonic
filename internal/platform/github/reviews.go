package github

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/platform"
)

// Revision is one observed GitHub revision. IssueState is OPEN or CLOSED,
// independent of the PR. Closed means closed without merge. MergedByType is
// the actor type reported by GitHub, if available.
type Revision = platform.Revision

// ErrMergeabilityPending means GitHub is still computing mergeability.
var ErrMergeabilityPending = errors.New("GitHub mergeability is pending")

// ErrReviewUncertain means the observation is incomplete or contradictory.
var ErrReviewUncertain = errors.New("cannot verify GitHub pull request revision and review evidence")

// Keep incomplete observations out of the revision returned to dispatch.
type incompleteRead struct {
	error
	facts Revision
}

func (e incompleteRead) Unwrap() error { return e.error }

// IncompleteEvidence returns display-only findings from a validated PR identity.
func IncompleteEvidence(err error) (Revision, bool) {
	var e incompleteRead
	ok := errors.As(err, &e)
	return e.facts, ok
}

// ObservePullRequest reads the current head, not the last locally recorded
// one. The caller can therefore verify the result of a repair. An empty
// verdict means no formal review by the designated Reviewer on this head.
// On failure, only a verified issue closure survives an incomplete read.
func (s *TokenSource) ObservePullRequest(ctx context.Context, repo string, issue, number, reviewerID int64, target, branch string) (_ Revision, failure error) {
	name, err := repoName(repo)
	if err != nil {
		return Revision{}, err
	}
	if s.binding.Role != Coder || reviewerID < 0 || (reviewerID == 0) != s.LocalReview || reviewerID == s.binding.BotID ||
		issue <= 0 || issue > math.MaxInt32 || number <= 0 || number > math.MaxInt32 ||
		issue == number || target == "" || branch == "" || target == branch {
		return Revision{}, errors.New("specify the registered GitHub Coder, independent Reviewer, issue, pull request and branches")
	}
	owner, _, _ := strings.Cut(repo, "/")
	var snapshot reviewSnapshot
	var issueState, title string
	var reviewPages, threadPages, commentPages pullPages
	comments := make(map[string]conversationComment)
	readComments := true
	reviews := make(map[string]formalReview)
	threads := make(map[string]bool)
	readReviews, readThreads := true, true
	var partial, display Revision
	defer func() {
		if failure != nil && display.HeadSHA != "" {
			failure = incompleteRead{failure, display}
		}
	}()
	for readReviews || readThreads || readComments {
		page, err := s.readReviewPage(ctx, map[string]any{
			"owner": owner, "name": name, "issue": issue, "number": number,
			"readComments": readComments, "commentCursor": commentPages.cursor,
			"readReviews": readReviews, "readThreads": readThreads,
			"reviewCursor": reviewPages.cursor, "threadCursor": threadPages.cursor,
		})
		if err != nil {
			return partial, err
		}
		pr := page.PullRequest
		if page.DatabaseID != s.binding.RepositoryID || !strings.EqualFold(page.NameWithOwner, repo) ||
			page.Issue.Number != issue || (page.Issue.State != "OPEN" && page.Issue.State != "CLOSED") {
			return partial, ErrReviewUncertain
		}
		if page.Issue.State == "CLOSED" {
			partial.IssueState = page.Issue.State
		}
		if pr.Number != number || !pr.valid(s.binding, target, branch) {
			return partial, ErrReviewUncertain
		}
		// Mergeability can settle between pages. Discard this read before
		// comparing snapshots so a retry starts with both cursors empty.
		if snapshot.Number != 0 && snapshot.Mergeable != pr.Mergeable && (snapshot.Mergeable == "UNKNOWN" || pr.Mergeable == "UNKNOWN") {
			display = Revision{}
			return partial, ErrMergeabilityPending
		}
		// Never combine pages from different heads or a concurrent merge.
		if snapshot.Number != 0 && (snapshot != pr.reviewSnapshot || issueState != page.Issue.State) {
			display = Revision{}
			return partial, ErrReviewUncertain
		}
		snapshot = pr.reviewSnapshot
		issueState = page.Issue.State
		title = page.Issue.Title
		if snapshot.State == "OPEN" {
			display = Revision{HeadSHA: snapshot.HeadRefOID, TargetSHA: snapshot.BaseRef.Target.OID, Conflict: snapshot.Mergeable == "CONFLICTING", MergeUnknown: snapshot.Mergeable == "UNKNOWN"}
		}
		if readComments {
			readComments, err = pr.Comments.advance(&commentPages)
			if err != nil {
				return partial, ErrReviewUncertain
			}
			for _, c := range pr.Comments.Nodes {
				if old, ok := comments[c.ID]; c.ID == "" || ok && old != c {
					return partial, ErrReviewUncertain
				}
				comments[c.ID] = c
			}
		}
		if readReviews {
			readReviews, err = pr.Reviews.advance(&reviewPages)
			if err != nil {
				return partial, ErrReviewUncertain
			}
			for _, review := range pr.Reviews.Nodes {
				if prev, ok := reviews[review.ID]; review.ID == "" || ok && prev != review {
					return partial, ErrReviewUncertain
				}
				reviews[review.ID] = review
			}
		}
		// A complete change request survives a later thread read failure.
		if !readReviews && display.HeadSHA != "" {
			if v, e := effectiveVerdict(reviews, reviewerID, snapshot.HeadRefOID); e == nil && (v == "CHANGES_REQUESTED" || v == "DISMISSED") {
				display.Verdict, display.ReviewObserved = v, true
			}
		}
		if display.MergeUnknown {
			// Complete the review connection on the same pending snapshot.
			// Thread counts cannot authorize a verdict and can wait for retry.
			if readReviews {
				readThreads = false
				continue
			}
			return partial, ErrMergeabilityPending
		}
		if readThreads {
			readThreads, err = pr.ReviewThreads.advance(&threadPages)
			if err != nil {
				return partial, ErrReviewUncertain
			}
			for _, thread := range pr.ReviewThreads.Nodes {
				if prev, ok := threads[thread.ID]; thread.ID == "" || thread.IsResolved == nil || ok && prev != *thread.IsResolved {
					return partial, ErrReviewUncertain
				}
				threads[thread.ID] = *thread.IsResolved
			}
		}
	}
	verdict, err := effectiveVerdict(reviews, reviewerID, snapshot.HeadRefOID)
	if err != nil {
		return partial, err
	}
	result := Revision{Evidence: platform.EvidenceDigest(reviews, threads, snapshot.UpdatedAt), IssueTitle: title, ReviewObserved: true,
		HeadSHA: snapshot.HeadRefOID, BaseSHA: snapshot.BaseRefOID, TargetSHA: snapshot.BaseRef.Target.OID, Verdict: verdict, IssueState: issueState,
		Conflict: snapshot.Mergeable == "CONFLICTING",
		Merged:   snapshot.State == "MERGED", Closed: snapshot.State == "CLOSED", MergedByType: snapshot.MergedBy.Kind,
	}
	for _, c := range comments {
		if c.Author.DatabaseID == s.binding.OwnerID {
			result.OwnerInputs.Add(c.ID, c.Body)
		}
	}
	for _, resolved := range threads {
		if !resolved {
			result.OpenThreads++
		}
	}
	return result, nil
}

type reviewSnapshot struct {
	pullIdentity
	BaseRefOID string
	Mergeable  string
	BaseRef    struct{ Target struct{ OID string } }
	MergedBy   struct {
		Kind string `json:"__typename"`
	}
	UpdatedAt time.Time
}

func (pr reviewSnapshot) valid(b Binding, target, branch string) bool {
	if pr.Author.Kind != b.authorKind() || pr.Author.DatabaseID != b.BotID || pr.HeadRepository.DatabaseID != b.RepositoryID ||
		pr.BaseRepository.DatabaseID != b.RepositoryID || pr.BaseRefName != target || pr.HeadRefName != branch || pr.UpdatedAt.IsZero() {
		return false
	}
	if !reviewOID(pr.HeadRefOID) || !reviewOID(pr.BaseRefOID) {
		return false
	}
	switch pr.State {
	case "OPEN":
		return pr.HeadRef.Target.OID == pr.HeadRefOID && reviewOID(pr.BaseRef.Target.OID) && (pr.Mergeable == "CONFLICTING" || pr.Mergeable == "MERGEABLE" || pr.Mergeable == "UNKNOWN")
	case "CLOSED", "MERGED":
		// GitHub retains the final OIDs even after a branch is deleted.
		return true
	default:
		return false
	}
}

func reviewOID(sha string) bool {
	raw, err := hex.DecodeString(sha)
	return err == nil && len(raw) == 20
}

type formalReview struct {
	ID, State, Body string
	SubmittedAt     time.Time
	Author          struct {
		Kind       string `json:"__typename"`
		DatabaseID int64
	}
	Commit struct{ OID string }
}

// Submission time, not creation time or response order, determines the
// effective formal review. A dismissal must not resurrect an older approval.
func effectiveVerdict(reviews map[string]formalReview, reviewerID int64, sha string) (string, error) {
	var latest formalReview
	conflict := false
	for _, r := range reviews {
		if r.Author.Kind != "Bot" || r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if r.Author.DatabaseID <= 0 {
			return "", ErrReviewUncertain
		}
		if r.Author.DatabaseID != reviewerID {
			continue
		}
		if !reviewOID(r.Commit.OID) {
			return "", ErrReviewUncertain
		}
		if r.Commit.OID != sha {
			continue
		}
		if r.SubmittedAt.IsZero() || (r.State != "APPROVED" && r.State != "CHANGES_REQUESTED" && r.State != "DISMISSED") {
			return "", ErrReviewUncertain
		}
		if r.SubmittedAt.After(latest.SubmittedAt) {
			latest = r
			conflict = false
		} else if r.SubmittedAt.Equal(latest.SubmittedAt) && r.State != latest.State {
			conflict = true
		}
	}
	if conflict {
		return "", ErrReviewUncertain
	}
	return latest.State, nil
}
