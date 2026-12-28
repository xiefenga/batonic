package gitlab

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Reject duplicate fields instead of accepting the last value for an
// ambiguous MR identity, action or approver.
func approvalObject(data []byte) map[string]json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(data))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[strings.ToLower(key)] != nil {
			return nil
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil
		}
		fields[strings.ToLower(key)] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil
	}
	return fields
}

func (a *approver) UnmarshalJSON(data []byte) error {
	user := approvalObject(data)["user"]
	id := approvalObject(user)["id"]
	if json.Unmarshal(id, &a.User.ID) != nil || a.User.ID <= 0 {
		return errReview
	}
	return nil
}

type approvalPage struct {
	session *ReviewSession
	rows    *[]approver
}

func (p approvalPage) UnmarshalJSON(data []byte) error {
	fields := approvalObject(data)
	if !p.session.matchesApproval(fields) {
		return errReview
	}
	return json.Unmarshal(fields["approved_by"], p.rows)
}

func (s *ReviewSession) matchesApproval(fields map[string]json.RawMessage) bool {
	if fields == nil {
		return false
	}
	if author, ok := fields["author"]; ok {
		id := approvalObject(author)["id"]
		if string(id) != strconv.FormatInt(s.reader.binding.Bot.ID, 10) {
			return false
		}
	}
	for key, want := range map[string]int64{
		"id": s.mrID, "iid": s.pull.Number, "project_id": s.reader.binding.ProjectID,
		"source_project_id": s.reader.binding.ProjectID, "target_project_id": s.reader.binding.ProjectID,
	} {
		if v, ok := fields[key]; ok && string(v) != strconv.FormatInt(want, 10) {
			return false
		}
	}
	for key, want := range map[string]string{"sha": s.round.HeadSHA, "source_branch": s.pull.Branch, "target_branch": s.pull.Target, "state": "opened"} {
		var got string
		if v, ok := fields[key]; ok && (json.Unmarshal(v, &got) != nil || got != want) {
			return false
		}
	}
	for _, key := range []string{"error", "errors", "message"} {
		if fields[key] != nil {
			return false
		}
	}
	return true
}

// An ID-bearing response must identify this MR. Compact responses must
// independently describe the authenticated user's action and membership.
// Aggregate approval and eligibility flags do not attribute a decision.
func (s *ReviewSession) validWrite(data []byte, approve bool) bool {
	fields := approvalObject(data)
	if !s.matchesApproval(fields) {
		return false
	}
	compact := fields["id"] == nil
	for _, key := range []string{"approved", "user_can_approve", "user_has_approved"} {
		v := fields[key]
		if v == nil && !compact {
			continue
		}
		if string(v) != "true" && string(v) != "false" {
			return false
		}
	}
	if v := fields["user_has_approved"]; v != nil && string(v) != strconv.FormatBool(approve) {
		return false
	}
	if v := fields["approved_by"]; compact || v != nil {
		var rows []approver
		if json.Unmarshal(v, &rows) != nil || rows == nil {
			return false
		}
		ids, err := approverIDs(rows)
		if err != nil || slices.Contains(ids, s.reviewer) != approve {
			return false
		}
	}
	return true
}
