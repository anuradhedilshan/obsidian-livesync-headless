package sync

import (
	"github.com/sergi/go-diff/diffmatchpatch"
)

// ThreeWayMerge attempts a conservative 3-way merge between ancestor, local, and remote text.
// Returns (mergedText, clean) where clean=false if both sides made overlapping edits.
func ThreeWayMerge(ancestor, local, remote string) (string, bool) {
	if local == remote {
		return local, true
	}
	if local == ancestor {
		return remote, true
	}
	if remote == ancestor {
		return local, true
	}

	dmp := diffmatchpatch.New()
	patches := dmp.PatchMake(ancestor, remote)
	merged, results := dmp.PatchApply(patches, local)
	for _, ok := range results {
		if !ok {
			return "", false
		}
	}
	return merged, true
}
