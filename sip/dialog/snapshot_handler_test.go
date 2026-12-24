package dialog_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

func snapshotRecorder() (dialog.SnapshotHandlerFunc, <-chan *dialog.Snapshot) {
	seen := make(chan *dialog.Snapshot, 4)
	return func(_ context.Context, snap *dialog.Snapshot) { seen <- snap }, seen
}

func TestDialog_SnapshotBinding(t *testing.T) {
	t.Parallel()

	t.Run("current and terminal", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dlg, _ := diagWithRoutes(t, header.RecordRoute{{URI: looseRouteURI()}})
			dialogcore.MarkUACAckSent(dlg)
			stable := mustSnapshot(t, dlg)
			handler, seen := snapshotRecorder()
			unbind := dlg.BindSnapshotHandler(handler)
			first := <-seen
			assertSameSnap(t, *stable, *first)
			hop, ok := first.RouteSet[0].URI.(*sip.URI)
			if !ok {
				t.Fatalf("first route URI type = %T, want *sip.URI", first.RouteSet[0].URI)
			}
			hop.Addr = sip.MakeHostAddr("evil.example.test")
			if err := dlg.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
			}
			second := <-seen
			if second.Revision != first.Revision+1 || second.State != dialog.StateTerminated {
				t.Fatalf("terminal snapshot = %+v, want terminated revision %d", second, first.Revision+1)
			}
			hop, ok = second.RouteSet[0].URI.(*sip.URI)
			if !ok || hop.Addr.Host() != "192.0.2.20" {
				t.Fatalf("terminal route = %v, want 192.0.2.20", second.RouteSet[0].URI)
			}
			unbind()
			unbind()
			defer dlg.BindSnapshotHandler(handler)()
			assertSameSnap(t, *second, *<-seen)
			synctest.Wait()
			if len(seen) != 0 {
				t.Fatalf("extra terminal snapshots = %d, want 0", len(seen))
			}
		})
	})

	t.Run("first commit concurrent with bind", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dlg, _ := diagWithRoutes(t, nil)
			handler, seen := snapshotRecorder()
			concurrent, raced := snapshotRecorder()
			defer dlg.BindSnapshotHandler(handler)()
			synctest.Wait()
			if len(seen) != 0 {
				t.Fatalf("pre-ACK snapshots = %d, want 0", len(seen))
			}
			go dialogcore.MarkUACAckSent(dlg)
			defer dlg.BindSnapshotHandler(concurrent)()
			synctest.Wait()
			if len(seen) != 1 || len(raced) != 1 {
				t.Fatalf("first commit deliveries (early, concurrent) = (%d, %d), want (1, 1)", len(seen), len(raced))
			}
			assertSameSnap(t, *mustSnapshot(t, dlg), *<-seen)
			assertSameSnap(t, *mustSnapshot(t, dlg), *<-raced)
			release := dialogcore.BeginExchange(dlg)
			defer dlg.BindSnapshotHandler(handler)()
			synctest.Wait()
			if len(seen) != 0 {
				t.Fatalf("busy dialog snapshots = %d, want 0", len(seen))
			}
			release()
		})
	})

	t.Run("manager lease", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var manager dialog.Manager
			dlg, _ := diagWithRoutes(t, nil)
			dialogcore.MarkUACAckSent(dlg)
			if err := manager.RegisterDialog(dlg); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}
			handler, seen := snapshotRecorder()
			late, afterRestore := snapshotRecorder()
			defer manager.BindSnapshotHandler(handler)()
			if !manager.UnregisterDialog(dlg) {
				t.Fatal("Manager.UnregisterDialog() = false, want true")
			}
			restored := restoreJSONDialog(t, newElem(t), mustSnapshot(t, dlg))
			if err := manager.RegisterDialog(restored); err != nil {
				t.Fatalf("Manager.RegisterDialog(restored) error = %v, want nil", err)
			}
			defer manager.BindSnapshotHandler(late)()
			if err := dlg.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("detached Dialog.Terminate() error = %v, want nil", err)
			}
			synctest.Wait()
			if got := len(seen) + len(afterRestore); got != 0 {
				t.Fatalf("manager replay or detached snapshots = %d, want 0", got)
			}
			if err := manager.Close(); err != nil {
				t.Fatalf("Manager.Close() error = %v, want nil", err)
			}
			synctest.Wait()
			if len(seen) != 1 || len(afterRestore) != 1 {
				t.Fatalf("manager terminal deliveries = (%d, %d), want (1, 1)", len(seen), len(afterRestore))
			}
			assertSameSnap(t, *mustSnapshot(t, restored), *<-seen)
			assertSameSnap(t, *mustSnapshot(t, restored), *<-afterRestore)
		})
	})
}
