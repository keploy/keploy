package agent

import (
	"fmt"
	"strings"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
)

// readKindFromDisk points the proxy's reads of the staged set's recordings of
// a kind (SetRecordedOfKind) at the on-disk store at every staging, under
// either switch: a test's own are on disk until it opens, and a parser that
// holds a call until a later window serves it holds it only while the set
// still holds an unserved recording of it
// (integrations.UnservedRecordingFinder), those on disk too. A set kept all
// resident sets none for SetRecordedOfKind, while SetRecordedAll always
// supplies the complete staged set (both resident and on-disk, every kind)
// for set-wide origin indexing.
func (a *Agent) readKindFromDisk() {
	if rk, ok := a.Proxy.(coreAgent.RecordedOfKindSetter); ok {
		_ = rk.SetRecordedOfKind(a.diskRecordedOfKind())
	}
	if ra, ok := a.Proxy.(coreAgent.RecordedAllSetter); ok {
		_ = ra.SetRecordedAll(a.allRecordedForOriginIndex())
	}
}

// allRecordedForOriginIndex returns a complete-set enumerator over EVERY
// recording currently stored on the agent across all kinds — both resident
// (filtered + unfiltered) and on-disk (diskMocks + unfilteredDisk) — each once
// by name. Returns nil if no ClientMockStorage has been stored yet.
func (a *Agent) allRecordedForOriginIndex() func(visit func(name string, load func() (*models.Mock, error)) bool) error {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return nil
	}
	storage.mu.RLock()
	resident := make([]*models.Mock, 0, len(storage.filtered)+len(storage.unfiltered))
	resident = append(resident, storage.filtered...)
	resident = append(resident, storage.unfiltered...)
	var disks []*proxyPkg.DiskMocks
	if storage.diskMocks != nil {
		disks = append(disks, storage.diskMocks)
	}
	if storage.unfilteredDisk != nil {
		disks = append(disks, storage.unfilteredDisk)
	}
	storage.mu.RUnlock()
	return func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		seen := make(map[string]struct{}, len(resident))
		unnamed := 0
		for _, mk := range resident {
			if mk == nil {
				continue
			}
			name := mk.Name
			if name != "" {
				if _, dup := seen[name]; dup {
					continue
				}
				seen[name] = struct{}{}
			} else {
				unnamed++
				name = fmt.Sprintf("__resident_%d", unnamed)
			}
			m := mk
			if !visit(name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		for diskIdx, d := range disks {
			stopped := false
			err := d.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
				// Namespace synthetic unnamed "__disk_<off>" entries per disk
				// so unnamed mocks at identical byte offsets across diskMocks
				// and unfilteredDisk never collide in seen.
				if strings.HasPrefix(name, "__disk_") {
					name = fmt.Sprintf("__disk%d_%s", diskIdx, name[len("__disk_"):])
				} else if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
		return nil
	}
}
