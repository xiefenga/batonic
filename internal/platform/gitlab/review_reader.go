package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/xiefenga/batonic/internal/platform"
)

// ReviewSession belongs to a single serialized Reviewer run. Discard it on
// restart, cancellation, or a change of revision or round.
type ReviewSession struct {
	mu                  sync.Mutex
	reader              *Reader
	pull                PullRequest
	round               ReviewRound
	reviewer            int64
	token               string
	requests            bool
	proof               ApprovalProof
	mrID                int64
	attempted           bool
	withdrawalAttempted bool
}

// PreparedReadOnly reports whether preparation never attempted an approval write.
func (s *ReviewSession) PreparedReadOnly() bool {
	return s != nil && !s.withdrawalAttempted
}

// ErrPreparationCancelled marks cancellation before any approval write.
var ErrPreparationCancelled = errors.New("GitLab read-only review preparation cancelled")

var errReview = errors.New("cannot verify GitLab review evidence for this MR revision")

func (r *Reader) openRevision(ctx context.Context, p PullRequest) (int64, error) {
	return r.readOpen(ctx, p, false)
}

// readOpen permits independent evidence reads on a conflicted MR. Preparation
// and approval writes always go through openRevision.
func (r *Reader) readOpen(ctx context.Context, p PullRequest, allowConflict bool) (int64, error) {
	m, err := r.pull(ctx, p)
	if err != nil {
		return 0, err
	}
	if m.State != "opened" || !allowConflict && m.conflict() {
		return 0, ErrPullRequestUncertain
	}
	return m.ID, nil
}

type approver struct{ User account }

func (s *ReviewSession) approvals(ctx context.Context) ([]int64, error) {
	rows, err := collectPages(ctx, s.reader, fmt.Sprintf("merge_requests/%d/approvals", s.pull.Number), func(a *[]approver) any {
		return &approvalPage{s, a}
	})
	if err != nil {
		return nil, fmt.Errorf("read GitLab approvals: %w", err)
	}
	return approverIDs(rows)
}

func approverIDs(rows []approver) ([]int64, error) {
	var ids []int64
	for _, row := range rows {
		if row.User.ID <= 0 || slices.Contains(ids, row.User.ID) {
			return nil, errReview
		}
		ids = append(ids, row.User.ID)
	}
	slices.Sort(ids)
	return ids, nil
}

// PrepareReview verifies the registered Reviewer, withdraws its retained
// approval if necessary and checks absence before allowing a fresh review.
// Set requests only for deployments supporting per-user change requests.
func (r *Reader) PrepareReview(ctx context.Context, p PullRequest, round ReviewRound, b Binding, token string, requests bool) (*ReviewSession, error) {
	return r.PrepareReviewAt(ctx, p, round, b, token, requests, 0)
}

// PrepareReviewAt additionally pins the MR ID observed before recovery.
func (r *Reader) PrepareReviewAt(ctx context.Context, p PullRequest, round ReviewRound, b Binding, token string, requests bool, expectedMR int64) (*ReviewSession, error) {
	return r.prepareReview(ctx, p, round, b, token, requests, expectedMR, true)
}

// RetryReviewAt refuses any retained approval instead of withdrawing it.
func (r *Reader) RetryReviewAt(ctx context.Context, p PullRequest, round ReviewRound, b Binding, token string, expectedMR int64) (*ReviewSession, error) {
	if expectedMR <= 0 {
		return nil, ErrPullRequestUncertain
	}
	return r.prepareReview(ctx, p, round, b, token, true, expectedMR, false)
}

func (r *Reader) prepareReview(ctx context.Context, p PullRequest, round ReviewRound, b Binding, token string, requests bool, expectedMR int64, withdraw bool) (_ *ReviewSession, err error) {
	if b.Project != r.binding.Project || b.ProjectID != r.binding.ProjectID || b.OwnerID != r.binding.OwnerID ||
		b.Role != "Reviewer" || b.Bot.ID <= 0 || b.Bot.ID == b.OwnerID || b.Bot.ID == r.binding.Bot.ID ||
		round.Number <= 0 || round.HeadSHA != p.HeadSHA || token == "" || strings.ContainsAny(token, " \r\n\t\x00") {
		return nil, errReview
	}
	s := &ReviewSession{reader: r, pull: p, round: round, reviewer: b.Bot.ID, token: token, requests: requests}
	defer func() {
		if err != nil && ctx.Err() != nil && s.PreparedReadOnly() {
			err = errors.Join(ErrPreparationCancelled, err)
		}
	}()
	var user account
	if _, err := r.request(ctx, http.MethodGet, b.Host+"/api/v4/user", token, &user); err != nil {
		return nil, err
	}
	if user.ID != b.Bot.ID || user.State != "active" {
		return nil, errReview
	}
	id, err := r.openRevision(ctx, p)
	if err != nil {
		return nil, err
	}
	if expectedMR != 0 && id != expectedMR {
		return nil, ErrPullRequestUncertain
	}
	s.mrID = id
	ids, err := s.approvals(ctx)
	if err != nil {
		return nil, err
	}
	if slices.Contains(ids, s.reviewer) {
		if !withdraw {
			return nil, ErrPullRequestUncertain
		}
		if err := s.write(ctx, false); err != nil {
			return nil, err
		}
	}
	if current, err := r.openRevision(ctx, p); err != nil || current != s.mrID {
		return nil, ErrPullRequestUncertain
	}
	return s, nil
}

func (s *ReviewSession) write(ctx context.Context, approve bool) error {
	action := "unapprove"
	if approve {
		action = "approve?sha=" + s.round.HeadSHA
	}
	if current, err := s.reader.openRevision(ctx, s.pull); err != nil || current != s.mrID {
		return ErrPullRequestUncertain
	}
	url := fmt.Sprintf("%s/api/v4/projects/%d/merge_requests/%d/%s", s.reader.binding.Host, s.reader.binding.ProjectID, s.pull.Number, action)
	if !approve {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Even a failed POST may have reached GitLab.
		s.withdrawalAttempted = true
	}
	var result json.RawMessage
	if _, err := s.reader.request(ctx, http.MethodPost, url, s.token, &result); err != nil || !s.validWrite(result, approve) {
		return errors.New("verify GitLab approval write outcome before continuing")
	}
	ids, err := s.approvals(ctx)
	if err != nil || slices.Contains(ids, s.reviewer) != approve {
		return errReview
	}
	if current, err := s.reader.openRevision(ctx, s.pull); err != nil || current != s.mrID {
		return ErrPullRequestUncertain
	}
	return nil
}

// Approve submits an explicit Reviewer decision. Never call this merely
// because a turn ended. A successful SHA-guarded write and a separate active
// approval read are both required. Never retry ambiguous writes automatically.
func (s *ReviewSession) Approve(ctx context.Context) error {
	return s.approve(ctx, nil)
}

func (s *ReviewSession) approve(ctx context.Context, submission func(context.Context) func(context.Context) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempted {
		return errReview
	}
	var release func(context.Context) bool
	if submission != nil {
		release = submission(ctx)
		if release == nil {
			return errReview
		}
	}
	ids, err := s.approvals(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(ids, s.reviewer) {
		return errReview
	}
	if release != nil && !release(ctx) {
		return errReview
	}
	s.attempted = true
	if err := s.write(ctx, true); err != nil {
		return err
	}
	s.proof = ApprovalProof{s.reviewer, s.round}
	return nil
}

type discussion struct {
	ID    string
	Notes []struct {
		ID                           int64
		Author                       account
		Resolvable, Resolved, System *bool
		Position                     *struct {
			Head string `json:"head_sha"`
		}
		Suggestions []struct{ ID int64 }
		Body        string
	}
}

// discussionLabel accepts emphasis around the label, colon or entire
// finding. Unpaired markers on a recognized label leave intent ambiguous.
func discussionLabel(line string) (label, detail string, balanced bool) {
	if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "+ ") {
		line = strings.TrimSpace(line[2:])
	}
	raw, detail, ok := strings.Cut(line, ":")
	if !ok {
		return "", "", true
	}
	plain := strings.TrimLeft(raw, "*_")
	marker := raw[:len(raw)-len(plain)]
	label = strings.TrimRight(plain, "*_")
	switch {
	case plain == label+marker:
		return label, detail, true
	case plain == label && strings.HasPrefix(detail, marker):
		return label, strings.TrimPrefix(detail, marker), true
	case plain == label && strings.HasSuffix(detail, marker):
		return label, strings.TrimSuffix(detail, marker), true
	default:
		return label, detail, false
	}
}

// GitLab resolvability describes thread state, not review intent. Only
// explicit labels in Reviewer prose establish a required fix. Never treat
// replacement code inside a suggestion as review instructions.
func blockingFinding(body string, hasSuggestions bool) (bool, error) {
	ambiguous := errors.New("cannot verify GitLab discussion intent: label the finding as blocking or optional")
	if strings.TrimSpace(body) == "" {
		return false, ambiguous
	}
	var prose, blocking, optional bool
	var fence string
	for line := range strings.SplitSeq(body, "\n") {
		// Four spaces or a tab reach the first Markdown code column.
		content := strings.TrimLeft(line, " ")
		if len(line)-len(content) >= 4 || strings.HasPrefix(content, "\t") {
			continue
		}
		line = strings.TrimSpace(content)
		if line == "" {
			continue
		}
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			info := strings.TrimLeft(line, line[:1])
			fence = line[:len(line)-len(info)]
			if strings.HasPrefix(strings.TrimSpace(info), "suggestion") {
				hasSuggestions = true
			}
			continue
		}
		prose = true
		label, detail, balanced := discussionLabel(line)

		switch strings.ToLower(label) {
		case "blocking", "required fix":
			if !balanced || strings.TrimSpace(detail) == "" {
				return false, ambiguous
			}
			blocking = true
		case "optional", "non-blocking", "suggestion", "question":
			if !balanced {
				return false, ambiguous
			}
			optional = true
		}
	}
	if fence != "" || blocking && optional || hasSuggestions && prose && !blocking && !optional {
		return false, ambiguous
	}
	return blocking, nil
}

// OwnerInputs reads owner discussion fingerprints without consulting approvals.
func (r *Reader) OwnerInputs(ctx context.Context, p PullRequest) (platform.ReviewInputs, error) {
	_, inputs, err := r.discussions(ctx, p)
	return inputs, err
}

func (r *Reader) discussions(ctx context.Context, p PullRequest) ([]discussion, platform.ReviewInputs, error) {
	var inputs platform.ReviewInputs
	threads, err := pages[discussion](ctx, r, fmt.Sprintf("merge_requests/%d/discussions", p.Number))
	if err != nil {
		return nil, "", fmt.Errorf("read GitLab discussions: %w", err)
	}
	seen := map[string]bool{}
	for _, thread := range threads {
		if thread.ID == "" || seen[thread.ID] || len(thread.Notes) == 0 {
			return nil, "", errReview
		}
		seen[thread.ID] = true
		root := thread.Notes[0]
		if root.Position == nil || root.Position.Head == p.HeadSHA {
			for _, note := range thread.Notes {
				if note.Author.ID == r.binding.OwnerID && note.ID > 0 && note.System != nil && !*note.System && (note.Position == nil || note.Position.Head == p.HeadSHA) {
					inputs.Add(fmt.Sprint(note.ID), note.Body)
				}
			}
		}
	}
	return threads, inputs, nil
}

func (s *ReviewSession) signals(ctx context.Context, e *ReviewEvidence) error {
	path := fmt.Sprintf("merge_requests/%d/", s.pull.Number)
	threads, inputs, err := s.reader.discussions(ctx, s.pull)
	if err != nil {
		return err
	}
	e.OwnerInputs = inputs
	for _, thread := range threads {
		n := thread.Notes[0] // Replies cannot turn an unrelated thread into a finding.
		if n.Resolvable == nil {
			return errReview
		}
		if !*n.Resolvable {
			continue
		}
		if n.Resolved == nil || n.Author.ID <= 0 || n.System == nil {
			return errReview
		}
		if *n.Resolved || *n.System || n.Author.ID != s.reviewer {
			continue
		}
		if n.ID <= 0 || n.Position == nil || !validRevision(s.pull.Target, s.pull.Branch, n.Position.Head) {
			return errReview
		}
		if n.Position.Head != s.round.HeadSHA {
			continue
		}
		blocking, err := blockingFinding(n.Body, len(n.Suggestions) > 0)
		if err != nil {
			return err
		}
		if blocking {
			e.Notes = append(e.Notes, Note{Evidence: platform.EvidenceDigest(thread.ID, n), AuthorID: n.Author.ID, Resolvable: true, Finding: true})
		}
	}
	if !s.requests {
		return nil
	}
	reviewers, err := pages[struct {
		User  account
		State string
	}](ctx, s.reader, path+"reviewers")
	if errors.Is(err, readStatus(http.StatusNotFound)) {
		e.SupportsChangeRequests = false
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify GitLab change requests: %w", err)
	}
	actors := map[int64]bool{}
	for _, v := range reviewers {
		if v.User.ID <= 0 || actors[v.User.ID] {
			return errReview
		}
		actors[v.User.ID] = true
		switch v.State {
		case "requested_changes":
			e.ActiveChangeRequests = append(e.ActiveChangeRequests, v.User.ID)
		case "unreviewed", "review_started", "reviewed", "approved", "unapproved", "review_failed":
		default:
			return errReview
		}
	}
	return nil
}

// Observe reads active review facts between matching MR and approval reads.
// A missing proof leaves a retained approval in conflict in Verdict.
func (s *ReviewSession) Observe(ctx context.Context) (ReviewEvidence, error) {
	return s.observe(ctx, false)
}

func (s *ReviewSession) observe(ctx context.Context, allowConflict bool) (ReviewEvidence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempted && s.proof.ActorID == 0 {
		return ReviewEvidence{}, errReview
	}
	id, err := s.reader.readOpen(ctx, s.pull, allowConflict)
	if err != nil {
		return ReviewEvidence{}, err
	}
	if id != s.mrID {
		return ReviewEvidence{}, ErrPullRequestUncertain
	}
	ids, err := s.approvals(ctx)
	if err != nil {
		return ReviewEvidence{}, err
	}
	e := ReviewEvidence{Observed: s.round, ApprovedBy: ids, SupportsChangeRequests: s.requests}
	if !slices.Contains(ids, s.reviewer) {
		s.proof = ApprovalProof{}
	}
	if err := s.signals(ctx, &e); err != nil {
		return ReviewEvidence{}, err
	}
	after, err := s.approvals(ctx)
	if err != nil {
		return ReviewEvidence{}, err
	}
	if !slices.Contains(after, s.reviewer) {
		s.proof = ApprovalProof{}
	}
	if !slices.Equal(ids, after) {
		return ReviewEvidence{}, errReview
	}
	if current, err := s.reader.readOpen(ctx, s.pull, allowConflict); err != nil || current != s.mrID {
		return ReviewEvidence{}, ErrPullRequestUncertain
	}
	slices.SortFunc(e.Notes, func(a, b Note) int { return strings.Compare(a.Evidence, b.Evidence) })
	slices.Sort(e.ActiveChangeRequests)
	e.Approval = s.proof
	return e, nil
}
