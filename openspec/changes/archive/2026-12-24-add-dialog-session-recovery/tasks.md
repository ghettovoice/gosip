# Tasks

## 1. Separate observation from recovery

- [x] 1.1 Add failing concurrent accessor tests in `sip/dialog/dialog_test.go` for getter reads across early, busy and terminated legs. Verify mutation isolation, introduce direct accessors, migrate observation readers including fork checks to `dlg.State()`, retain committed event payload semantics, and verify all callers compile.
- [x] 1.2 Extend `TestSnapshot_JSON` first, then implement fallible version 1 capture, deep copies and `Restorable()`. Check routes, parties, both sequence baselines, unset counters, revision, time and terminal reason across JSON; document the breaking change in `sip/dialog` GoDoc.
- [x] 1.3 Test valid, malformed or mismatched, repeated, failed, and bypassed `Dialog.SendAck` behavior before implementation. Verify retransmission after termination through a retained prepared ACK, failed sends leave no initial ACK evidence, there is no public marker, and UAS matching ACK and Timer L remain separate. Implement `Dialog.SendAck` and managed ACK gates; verify only successful transport handoff enables confirmed capture and existing BYE rules still pass.

## 2. Commit stable state and restore standalone dialogs

- [x] 2.1 Add deterministic overlap tests in `sip/internal/dialogcore` and `sip/useragent` before tracking managed ordinary `Dialog.DoRequest` and `Session.DoRequest` exchanges, BYE, and both re-INVITE directions including `Session.DoReInvite`. Assert inspectable capture errors until the last active exchange settles, including pending mandatory ACK, with no stale fallback.
- [x] 2.2 Test and implement commit stamping. Verify reads and retransmissions preserve revision and time, changed CSeq after rejection and accepted target refresh advance revision, and termination supersedes unfinished exchanges exactly once.
- [x] 2.3 Test `dialog.RestoreDialog` with nil and typed-nil `attempts`, corrupt identity, invalid routing, unsupported versions, bad counters, missing ACK and terminal snapshots. Implement validation and reconstruction; assert no `RequestAttemptProducer` call, route, replay or network side effect.
- [x] 2.4 Register JSON-restored UAC and UAS legs through `Manager.RegisterDialog`. Verify manager-scoped conflicts, independent forks, strict/loose routing, stale remote rejection, next local CSeq and exhaustion without wrap. Document explicit registration and caller coordination of external exchanges.

## 3. Publish dialog snapshots

- [x] 3.1 Write bind-versus-commit tests first. Implement dialog and manager handler interfaces, function adapters and bindings. Assert current-then-future object delivery, no stale replay while busy, future-only manager delivery and no restore or detach publication.
- [x] 3.2 Block one subscriber and mutate its copy during manager dispatch tests. Implement independent per-leg FIFO delivery outside locks; verify continued signaling, unaffected observers, reentrant unsubscribe, final reason delivery and late terminal subscription. Document backlog and durability limits.

## 4. Capture managed sessions

- [x] 4.1 Test initial UAC/UAS branches and target refresh before adding `SessionSnapshot` and `Session.Snapshot()`. Verify JSON preserves the original AOR, optional last advertised local Contact and the matching dialog revision, without live dependencies or cross-fork metadata.
- [x] 4.2 Add session and UA snapshot bindings driven by those same commits. Test current versus future-only delivery, independent copies, final termination and unsubscribe under races; document both binding scopes in `docs/useragent.md`.

## 5. Restore managed sessions

- [x] 5.1 Add registry race tests before staging `UserAgent.RestoreSession`. Verify concurrent restores have one winner, occupied IDs reject all revisions, malformed input and pre-commit cancellation leave no residue, and a racing BYE sees only a miss or a complete session.
- [x] 5.2 Extend endpoint lifecycle tests before adding restore admission. Verify pre-start lookup and subscriptions without sends or sequence consumption through either handle, readiness at first traffic, running restore, rejection during startup and shutdown, and local cleanup without BYE on failed startup or pre-start close.
- [x] 5.3 Establish a call, round-trip a stable session through JSON and restore on a replacement UA. Check silence including setup and historical callbacks, changed AOR/Contact acceptance, and continued revisions. In separate cases verify inbound BYE receives 200 and outbound BYE uses the saved routing and next CSeq after target refresh.
- [x] 5.4 Update `docs/useragent.md`, `docs/architecture.md` and the recovery section of `docs/useragent-design.md`. Cross-check API names, migration, endpoint dependencies, crash windows, reachability and application ownership against the passing flows.

## 6. Integration checks

- [x] 6.1 Run `go test -race -vet=all -timeout=3m ./sip/internal/dialogcore ./sip/dialog ./sip/useragent` and resolve failures or race reports.
- [x] 6.2 Run `task lint`, `task test:all` and `git diff --check`; require clean results across the repository.

## 7. Encapsulate outbound dialog operations (supersedes the prepared ACK API in 1.3)

- [x] 7.1 Test options first, then implement detached Headers and Body, MaxForwards and RPort. Move Content-Type into Headers and reject invalid or protected headers before allocation or dispatch. Migrate DoRequest callers and remove public Dialog.NewRequest.
- [x] 7.2 Test and implement per-fork credential capture, internal ACK preparation and SendAck(ctx, opts...) error. Remove public Dialog.NewAck. Cover concurrent preparation, failed delivery and retry, changed options, target refresh, terminal replay, restored rejection and snapshot isolation.
- [x] 7.3 Migrate managed INVITE branches to shared preparation. Extend TestUserAgent_InviteAckReplay to assert unchanged terminal revision and no extra publication. Verify managed ownership, negotiated answers, fork isolation and cleanup.
- [x] 7.4 Migrate remaining callers, examples and documentation. Repeat the checks in 6.1 and 6.2 and verify the revised OpenSpec scenarios.
