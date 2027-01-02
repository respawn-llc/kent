package tools

import (
	"testing"
	"testing/synctest"
)

func TestOverlappingPatchWaitsForEveryTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseX := LockFileAccessPaths([]string{"a/../x"})
		releaseY := LockFileAccessPaths([]string{"y"})
		acquired := make(chan func(), 1)
		go func() {
			acquired <- LockFileAccessPaths([]string{"z", "./x", "y", "x"})
		}()
		synctest.Wait()
		if len(acquired) != 0 {
			t.Fatal("overlapping patch acquired locked paths")
		}
		releaseY()
		synctest.Wait()
		if len(acquired) != 0 {
			t.Fatal("equivalent path was still locked")
		}
		releaseZ := LockFileAccessPaths([]string{"z"})
		releaseX()
		synctest.Wait()
		if len(acquired) != 0 {
			t.Fatal("patch missed a newly acquired target")
		}
		releaseZ()
		unlock := <-acquired
		unlock()
	})
}
