package workflow

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xiefenga/batonic/internal/platform"
)

// DependencyCycle returns a reachable cycle, including the repeated endpoint.
func DependencyCycle(root int64, edges map[int64][]int64) string {
	seen := map[int64]bool{}
	var path []int64
	var visit func(int64) string
	visit = func(n int64) string {
		if i := slices.Index(path, n); i >= 0 {
			var refs []string
			for _, v := range path[i:] {
				refs = append(refs, fmt.Sprintf("#%d", v))
			}
			return "cycle " + strings.Join(append(refs, fmt.Sprintf("#%d", n)), " → ")
		}
		if seen[n] {
			return ""
		}
		seen[n] = true
		path = append(path, n)
		for _, child := range edges[n] {
			if reason := visit(child); reason != "" {
				return reason
			}
		}
		path = path[:len(path)-1]
		return ""
	}
	return visit(root)
}

// DeliveryWait requires one unambiguous closing change merged into target.
func DeliveryWait(number int64, target string, changes []platform.ClosingChange) string {
	for _, c := range changes {
		if c != changes[0] {
			return fmt.Sprintf("ambiguous changes #%d", number)
		}
	}
	if len(changes) == 0 || !changes[0].Merged {
		return fmt.Sprintf("awaiting merge #%d", number)
	}
	if changes[0].Target != target {
		return fmt.Sprintf("wrong target #%d", number)
	}
	return ""
}
