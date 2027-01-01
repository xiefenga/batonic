package workflow

// AutoMergeScope identifies what a task opt-in covers. A new head on the
// same change retains consent but needs fresh readiness checks and intent.
type AutoMergeScope struct {
	ProjectID, TaskID, PullRequest int64
	Target, Method                 string
}

// AutoMergeOverride records a trusted operator's task choice. The zero value
// inherits the project's policy. Off applies to the entire task.
type AutoMergeOverride struct {
	Off   bool
	OptIn *AutoMergeScope
}

// Consents reports only whether automatic submission has operator consent.
// The caller must resolve trusted settings, validate provider support for the
// method and recheck readiness and controls through the shared merge service.
func (o AutoMergeOverride) Consents(mode string, current AutoMergeScope) bool {
	if o.Off || current.ProjectID <= 0 || current.TaskID <= 0 || current.PullRequest <= 0 ||
		current.Target == "" || (current.Method != "squash" && current.Method != "merge" && current.Method != "rebase") {
		return false
	}
	switch mode {
	case "manual", "confirm", "auto":
		if o.OptIn != nil {
			return *o.OptIn == current
		}
		return mode == "auto"
	default:
		return false
	}
}
