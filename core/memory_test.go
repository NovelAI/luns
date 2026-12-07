package core_test

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/NovelAI/luns/core/api"
)

// memoryBudget is the heap in use after a 50000-object view synced. The first
// measurement was 51.8 MiB on darwin/arm64 with Go 1.26; the budget adds about 50%.
const memoryBudget = 80 << 20

// A synced 50000-object view keeps core's heap within the budget.
func TestMemory50kObjects(t *testing.T) {
	if os.Getenv("LUNS_MEMTEST") == "" {
		t.Skip("set LUNS_MEMTEST=1 to run; it creates 50000 objects")
	}
	ns := env.Namespace(t, "memory")
	createConfigMaps(t, ns, 50000, nil)
	kc := env.NewKubeconfig().Admin("admin", "").Write(t, t.TempDir())
	h := newHarness(t, kc, nil)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := h.mark()
	id, err := h.c.OpenView(api.ViewSpec{Context: "admin", GVR: gvrConfigMaps, Namespaces: []string{ns}})
	if err != nil {
		t.Fatal(err)
	}
	h.waitView(start, id, api.ViewSynced, 5*time.Minute)
	eventually(t, time.Minute, "all rows", func() bool { return h.rows(id).Total == 50000 })
	// Drop the harness's event log so it does not count against core.
	h.mu.Lock()
	h.log = nil
	h.mu.Unlock()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	used := int64(after.HeapInuse) - int64(before.HeapInuse)
	t.Logf("heap in use for 50000 objects: %.1f MiB", float64(used)/(1<<20))
	if used > memoryBudget {
		t.Fatalf("heap in use %.1f MiB exceeds budget %d MiB", float64(used)/(1<<20), memoryBudget>>20)
	}
}
