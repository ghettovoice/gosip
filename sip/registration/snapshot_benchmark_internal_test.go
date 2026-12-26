package registration

import (
	"strconv"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/sip"
)

// Build confirmed state without measuring transactions or starting timers.
func benchmarkReg(b *testing.B, n int) *Registration {
	b.Helper()

	aor, contact, registrar := testURIs()
	reg, err := New(new(sip.Element), aor, contact, registrar)
	if err != nil {
		b.Fatalf("New() error = %v, want nil", err)
	}
	b.Cleanup(reg.Stop)
	now := time.Now().UTC()
	reg.binds = make([]*Binding, n)
	for i := range reg.binds {
		cnt := cloneRegURI(contact)
		cnt.User = sip.MakeUserInfo("contact" + strconv.Itoa(i))
		reg.binds[i] = &Binding{
			reg: reg, opts: reg.opts.Binding, route: regRoute{trgt: registrar},
			snap: BindingSnapshot{
				Contact: cnt, Active: true, ConfirmedAt: now, ExpiresAt: now.Add(10 * time.Minute),
			},
			refreshAt: now.Add(5 * time.Minute),
		}
	}

	reg.cseq, reg.hadGrant, reg.snapDirty = 1, true, true
	reg.mu.Lock()
	reg.commitSnapLocked(now)
	reg.mu.Unlock()

	if got := len(readSnap(b, reg).Bindings); got != n {
		b.Fatalf("Registration.Snapshot() bindings = %d, want %d", got, n)
	}
	b.ReportAllocs()
	return reg
}

func BenchmarkRegistrationSnapshot(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			reg := benchmarkReg(b, n)

			for b.Loop() {
				if _, err := reg.Snapshot(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRegistrationCommitSnapshot(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			reg := benchmarkReg(b, n)

			for b.Loop() {
				reg.mu.Lock()
				reg.snapDirty = true
				reg.commitSnapLocked(time.Now())
				reg.mu.Unlock()
			}

			if got := readSnap(b, reg).Revision; got != uint64(b.N)+1 {
				b.Fatalf("Snapshot.Revision = %d, want %d", got, b.N+1)
			}
		})
	}
}

func BenchmarkRestore(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			reg := benchmarkReg(b, n)
			snap := readSnap(b, reg)

			for b.Loop() {
				restored, err := Restore(reg.snd, snap)
				if err != nil {
					b.Fatal(err)
				}
				restored.Stop()
			}
		})
	}
}
