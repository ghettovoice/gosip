package registration

import (
	"bytes"
	"context"
	"iter"
	"log/slog"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

type regAuthenticator struct {
	calls atomic.Int32
}

func (a *regAuthenticator) AuthenticateRequest(_ context.Context, req *sip.RequestEnvelope, res *sip.ResponseEnvelope) error {
	a.calls.Add(1)
	resHdrs := res.Headers()
	req.WithMessage(func(msg *sip.Request) {
		creds := &header.BearerCredentials{Token: "registration-test-token"}
		if len(resHdrs.Get("WWW-Authenticate")) > 0 {
			msg.Headers.Append(&header.Authorization{AuthCredentials: creds})
		}
		if len(resHdrs.Get("Proxy-Authenticate")) > 0 {
			msg.Headers.Append(&header.ProxyAuthorization{AuthCredentials: creds})
		}
	})
	return nil
}

func regChals() (www, proxy sip.Header) {
	return &header.WWWAuthenticate{AuthChallenge: &header.DigestChallenge{Realm: "registration.test", Nonce: "www-nonce"}},
		&header.ProxyAuthenticate{AuthChallenge: &header.DigestChallenge{Realm: "registration.test", Nonce: "proxy-nonce"}}
}

func respondWithHdrs(tb testing.TB, wire wireRequest, status sip.ResponseStatus, hdrs ...sip.Header) {
	tb.Helper()

	msgHdrs := make(sip.Headers)
	for _, hdr := range hdrs {
		msgHdrs.Append(hdr)
	}
	res, err := wire.env.NewResponse(status, sip.ResponseOptions{Headers: msgHdrs})
	if err != nil {
		tb.Fatalf("sip.RequestEnvelope.NewResponse(%v) error = %v, want nil", status, err)
	}
	if wire.tx == nil {
		tb.Fatal("captured request carries no client transaction")
	}
	if err := wire.tx.RecvResponse(tb.Context(), res); err != nil {
		tb.Fatalf("sip.ClientTransaction.RecvResponse() error = %v, want nil", err)
	}
}

func respondMinExpires(tb testing.TB, wire wireRequest, minExpires time.Duration) {
	tb.Helper()
	respondWithHdrs(tb, wire, sip.ResponseStatusIntervalTooBrief, &header.MinExpires{Duration: minExpires})
}

func respondRedirect(tb testing.TB, wire wireRequest, target *sip.URI) {
	tb.Helper()
	respondWithHdrs(tb, wire, sip.ResponseStatusMovedTemporarily, header.Contact{{URI: target}})
}

func logicalReqIdent(tb testing.TB, wire wireRequest) (seq uint, branch string) {
	tb.Helper()

	req := wire.env.Message()
	cseq, ok := req.Headers.CSeq()
	if !ok || cseq == nil {
		tb.Fatal("wire request has no CSeq header")
	}
	via, ok := req.Headers.FirstVia()
	if !ok || via == nil {
		tb.Fatal("wire request has no Via header")
	}
	branch, _ = via.Branch()
	if branch == "" {
		tb.Fatal("wire request Via branch is empty")
	}
	return cseq.SeqNum, branch
}

func assertNextLogicalRegister(tb testing.TB, prev, curr wireRequest) {
	tb.Helper()

	prevSeq, prevBranch := logicalReqIdent(tb, prev)
	gotSeq, gotBranch := logicalReqIdent(tb, curr)
	if want := prevSeq + 1; gotSeq != want {
		tb.Errorf("logical REGISTER CSeq = %d, want previous+1 %d", gotSeq, want)
	}
	if gotBranch == prevBranch {
		tb.Error("logical REGISTER Via branch matches previous request, want fresh branch")
	}

	prevCallID, _ := prev.env.Message().Headers.CallID()
	gotCallID, _ := curr.env.Message().Headers.CallID()
	if gotCallID != prevCallID {
		tb.Errorf("logical REGISTER Call-ID = %q, want previous %q", gotCallID, prevCallID)
	}
}

func contactExpires(tb testing.TB, wire wireRequest) string {
	tb.Helper()

	contacts := wire.env.Message().Headers.Get("Contact")
	if len(contacts) != 1 {
		tb.Fatalf("wire Contact header values = %d, want 1", len(contacts))
	}
	contactHdr, ok := contacts[0].(header.Contact)
	if !ok || len(contactHdr) != 1 {
		tb.Fatalf("wire Contact header = %T %+v, want one address", contacts[0], contacts[0])
	}
	expires, _ := contactHdr[0].Params.Last("expires")
	return expires
}

func countRegAuthHdrs(wire wireRequest) int {
	hdrs := wire.env.Message().Headers
	return len(hdrs.Get("Authorization")) + len(hdrs.Get("Proxy-Authorization"))
}

func assertRegAuthHdrs(tb testing.TB, wire wireRequest, wantAuthz, wantProxyAuthz int) {
	tb.Helper()

	hdrs := wire.env.Message().Headers
	if got := len(hdrs.Get("Authorization")); got != wantAuthz {
		tb.Errorf("REGISTER Authorization headers = %d, want %d", got, wantAuthz)
	}
	if got := len(hdrs.Get("Proxy-Authorization")); got != wantProxyAuthz {
		tb.Errorf("REGISTER Proxy-Authorization headers = %d, want %d", got, wantProxyAuthz)
	}
}

func TestRegistration_Start_RequestSequence(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		auth := new(regAuthenticator)
		fx := newWireFixture(t, nil)
		opts := validOpts()
		opts.Authenticator = auth
		var logs bytes.Buffer
		opts.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		reg := newTestReg(t, fx, opts)

		done := startAsync(t.Context(), reg)
		first := fx.next(t)
		assertInitialRegister(t, first, opts.AOR, opts.Contact, opts.Registrar)
		if typ := first.tx.Type(); typ != sip.TransactionTypeClientNonInvite {
			t.Errorf("client transaction type = %v, want %v", typ, sip.TransactionTypeClientNonInvite)
		}
		if got := contactExpires(t, first); got != "600" {
			t.Errorf("first Contact expires = %q, want %q", got, "600")
		}

		www, proxy := regChals()
		respondWithHdrs(t, first, sip.ResponseStatusUnauthorized, www, proxy)
		second := fx.next(t)
		assertNextLogicalRegister(t, first, second)
		if got := countRegAuthHdrs(second); got != 2 {
			t.Errorf("authenticated REGISTER credential headers = %d, want 2", got)
		}
		if got := contactExpires(t, second); got != "600" {
			t.Errorf("authenticated Contact expires = %q, want %q", got, "600")
		}

		respondMinExpires(t, second, 900*time.Second)
		third := fx.next(t)
		assertNextLogicalRegister(t, second, third)
		if got := contactExpires(t, third); got != "900" {
			t.Errorf("interval retry Contact expires = %q, want %q", got, "900")
		}
		if got := countRegAuthHdrs(third); got != 2 {
			t.Errorf("interval retry credential headers = %d, want reapplied 2", got)
		}

		respondBindingContacts(t, third, header.Contact{
			bindingContactAddr(opts.Contact, new("600")),
		}, 0)
		got := awaitStart(t, done)
		if got.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", got.err)
		}
		if got.res == nil || got.res.Status() != sip.ResponseStatusOK {
			t.Errorf("Registration.Start() response = %+v, want final 200", got.res)
		}
		if calls := auth.calls.Load(); calls != 2 {
			t.Errorf("regAuthenticator.AuthenticateRequest() calls = %d, want 2 (challenge and saved reapply)", calls)
		}
		// The confirmation event precedes the worker's final log entry.
		synctest.Wait()
		fx.quiet(t, "after REGISTER sequence")
		for _, want := range []string{
			`"reason":"authentication"`,
			`"reason":"min_expires"`,
			`"level":"INFO","msg":"registration confirmed"`,
		} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("registration log missing %s", want)
			}
		}
		reg.Stop()
		reg.Stop()
		if got := strings.Count(logs.String(), `"level":"INFO","msg":"registration stopped"`); got != 1 {
			t.Errorf("registration stopped log count = %d, want 1", got)
		}
	})

	t.Run("sequential challenges", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			auth := new(regAuthenticator)
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Authenticator = auth
			reg := newTestReg(t, fx, opts)

			done := startAsync(t.Context(), reg)
			first := fx.next(t)
			www, proxy := regChals()
			respondWithHdrs(t, first, sip.ResponseStatusProxyAuthenticationRequired, proxy)

			second := fx.next(t)
			assertNextLogicalRegister(t, first, second)
			assertRegAuthHdrs(t, second, 0, 1)

			respondWithHdrs(t, second, sip.ResponseStatusUnauthorized, www)
			third := fx.next(t)
			assertNextLogicalRegister(t, second, third)
			assertRegAuthHdrs(t, third, 1, 1)

			respondMinExpires(t, third, 900*time.Second)
			fourth := fx.next(t)
			assertNextLogicalRegister(t, third, fourth)
			assertRegAuthHdrs(t, fourth, 1, 1)
			if got := contactExpires(t, fourth); got != "900" {
				t.Errorf("interval retry Contact expires = %q, want %q", got, "900")
			}

			respondBindingContacts(t, fourth, header.Contact{
				bindingContactAddr(opts.Contact, new("900")),
			}, 0)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			fx.quiet(t, "after sequential challenge REGISTER sequence")
		})
	})
}

func TestRegistration_Start_FinalBeforeSendReturns(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			tx, ok := sip.ClientTransactionFromContext(ctx)
			if !ok {
				return errors.ErrorWrap("missing client transaction")
			}
			res, err := req.NewResponse(sip.ResponseStatusForbidden)
			if err != nil {
				return errors.Wrap(err)
			}
			return errors.Wrap(tx.RecvResponse(ctx, res))
		}
		reg := newTestReg(t, fx, validOpts())

		ctx, cancel := context.WithTimeout(t.Context(), wireAttemptTimeout)
		defer cancel()
		got := awaitStart(t, startAsync(ctx, reg))
		res, err := got.res, got.err
		if err != nil || res == nil || res.Status() != sip.ResponseStatusForbidden {
			t.Fatalf("Registration.Start() = (%v, %v), want final 403 response and nil error", res, err)
		}
	})
}

func TestRegistration_Start_Retransmission(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg := newTestReg(t, fx, validOpts())
		done := startAsync(t.Context(), reg)
		first := fx.next(t)
		firstSeq, firstBranch := logicalReqIdent(t, first)

		time.Sleep(600 * time.Millisecond)
		retransmission := fx.next(t)
		gotSeq, gotBranch := logicalReqIdent(t, retransmission)
		if gotSeq != firstSeq {
			t.Errorf("retransmission CSeq = %d, want unchanged %d", gotSeq, firstSeq)
		}
		if gotBranch != firstBranch {
			t.Errorf("retransmission Via branch = %q, want unchanged %q", gotBranch, firstBranch)
		}

		respondBindingContacts(t, retransmission, header.Contact{
			bindingContactAddr(reg.Bindings()[0].Snapshot().Contact, new("600")),
		}, 0)
		got := awaitStart(t, done)
		if got.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", got.err)
		}
	})
}

func TestRegistration_Start_RetryLimits(t *testing.T) {
	t.Parallel()

	t.Run("authentication budget exhausted", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			auth := new(regAuthenticator)
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Authenticator = auth
			opts.MaxAuthAttempts = 1
			reg := newTestReg(t, fx, opts)
			done := startAsync(t.Context(), reg)

			first := fx.next(t)
			www, _ := regChals()
			respondWithHdrs(t, first, sip.ResponseStatusUnauthorized, www)
			second := fx.next(t)
			assertRegAuthHdrs(t, second, 1, 0)
			respondWithHdrs(t, second, sip.ResponseStatusUnauthorized, www)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil ordinary final response", got.err)
			}
			if got.res == nil || got.res.Status() != sip.ResponseStatusUnauthorized {
				t.Errorf("Registration.Start() response = %+v, want final 401", got.res)
			}
			if calls := auth.calls.Load(); calls != 1 {
				t.Errorf("regAuthenticator.AuthenticateRequest() calls = %d, want bounded 1", calls)
			}
			fx.quiet(t, "after exhausted authentication budget")
		})
	})

	t.Run("second interval rejection is final", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			done := startAsync(t.Context(), reg)

			first := fx.next(t)
			respondMinExpires(t, first, 900*time.Second)
			second := fx.next(t)
			if got := contactExpires(t, second); got != "900" {
				t.Errorf("interval retry Contact expires = %q, want %q", got, "900")
			}
			respondMinExpires(t, second, 1200*time.Second)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Start() error = %v, want nil ordinary final response", got.err)
			}
			if got.res == nil || got.res.Status() != sip.ResponseStatusIntervalTooBrief {
				t.Errorf("Start() response = %+v, want final second 423", got.res)
			}
			fx.quiet(t, "after second 423")
		})
	})

	t.Run("missing equal or lower Min-Expires is final", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name       string
			minExpires time.Duration
			useHeader  bool
		}{
			{"missing", 0, false},
			{"equal", 600 * time.Second, true},
			{"lower", 599 * time.Second, true},
			{"invalid zero", 0, true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					reg := newTestReg(t, fx, validOpts())
					done := startAsync(t.Context(), reg)
					first := fx.next(t)
					if tt.useHeader {
						respondMinExpires(t, first, tt.minExpires)
					} else {
						respond(t, first, sip.ResponseStatusIntervalTooBrief)
					}
					got := awaitStart(t, done)
					if got.err != nil {
						t.Fatalf("Registration.Start() error = %v, want nil ordinary final response", got.err)
					}
					if got.res == nil || got.res.Status() != sip.ResponseStatusIntervalTooBrief {
						t.Errorf("Registration.Start() response = %+v, want final 423", got.res)
					}
					fx.quiet(t, "after unusable Min-Expires")
				})
			})
		}
	})

	t.Run("mixed or duplicate Min-Expires headers are final", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name string
			hdrs []sip.Header
		}{
			{
				name: "duplicate valid typed headers",
				hdrs: []sip.Header{
					&header.MinExpires{Duration: 900 * time.Second},
					&header.MinExpires{Duration: 1200 * time.Second},
				},
			},
			{
				name: "mixed typed and untyped headers",
				hdrs: []sip.Header{
					&header.MinExpires{Duration: 900 * time.Second},
					&header.Any{Name: "Min-Expires", Value: "invalid"},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					reg := newTestReg(t, fx, validOpts())
					done := startAsync(t.Context(), reg)

					first := fx.next(t)
					respondWithHdrs(t, first, sip.ResponseStatusIntervalTooBrief, tt.hdrs...)
					got := awaitStart(t, done)
					if got.err != nil {
						t.Fatalf("Registration.Start() error = %v, want nil ordinary final response", got.err)
					}
					if got.res == nil || got.res.Status() != sip.ResponseStatusIntervalTooBrief {
						t.Errorf("Registration.Start() response = %+v, want final 423", got.res)
					}
					fx.quiet(t, "after unusable mixed or duplicate Min-Expires")
				})
			})
		}
	})

	t.Run("zero-only removal does not interval retry", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			_, contact, _ := testURIs()
			type exchangeResult struct {
				sent *sip.RequestEnvelope
				res  *sip.ResponseEnvelope
				err  error
			}
			done := make(chan exchangeResult, 1)
			go func() {
				sent, res, err := reg.exchange(t.Context(), reg.Bindings()[0], []contactChange{{cnt: contact, ttl: 0}})
				done <- exchangeResult{sent: sent, res: res, err: err}
			}()

			first := fx.next(t)
			if got := contactExpires(t, first); got != "0" {
				t.Errorf("removal Contact expires = %q, want %q", got, "0")
			}
			respondMinExpires(t, first, 900*time.Second)
			select {
			case got := <-done:
				if got.err != nil {
					t.Fatalf("Registration.exchange() error = %v, want nil ordinary final response", got.err)
				}
				if got.res == nil || got.res.Status() != sip.ResponseStatusIntervalTooBrief {
					t.Errorf("Registration.exchange() response = %+v, want final 423", got.res)
				}
			case <-time.After(wireAttemptTimeout):
				t.Fatal("Registration.exchange() did not return")
			}
			fx.quiet(t, "after zero-only removal 423")
		})
	})

	t.Run("shared send budget blocks authentication retry", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			auth := new(regAuthenticator)
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Authenticator = auth
			opts.RedirectPolicy = &RedirectPolicy{
				MaxAttempts: 1,
				AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) { return true, nil },
			}
			reg := newTestReg(t, fx, opts)
			done := startAsync(t.Context(), reg)

			first := fx.next(t)
			www, _ := regChals()
			respondWithHdrs(t, first, sip.ResponseStatusUnauthorized, www)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil ordinary final response", got.err)
			}
			if got.res == nil || got.res.Status() != sip.ResponseStatusUnauthorized {
				t.Errorf("Registration.Start() response = %+v, want final 401 retained at budget gate", got.res)
			}
			if calls := auth.calls.Load(); calls != 0 {
				t.Errorf("regAuthenticator.AuthenticateRequest() calls = %d, want 0 after shared budget exhaustion", calls)
			}
			fx.quiet(t, "after shared budget gate")
		})
	})
}

func TestRegistration_Start_Redirects(t *testing.T) {
	t.Parallel()

	t.Run("credentials do not cross approved target", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			auth := new(regAuthenticator)
			fx := newWireFixture(t, nil)
			redirected, err := sip.ParseURI("sip:redirected.example.test")
			if err != nil {
				t.Fatalf("sip.ParseURI() error = %v, want nil", err)
			}
			var approved atomic.Int32
			opts := validOpts()
			opts.Authenticator = auth
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					approved.Add(1)
					return target.Equal(redirected), nil
				},
			}
			reg := newTestReg(t, fx, opts)
			var mng Manager
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			done := startAsync(t.Context(), reg)
			first := fx.next(t)
			www, proxy := regChals()
			respondWithHdrs(t, first, sip.ResponseStatusUnauthorized, www, proxy)
			second := fx.next(t)
			if got := countRegAuthHdrs(second); got != 2 {
				t.Errorf("authenticated first-target request credential headers = %d, want 2", got)
			}
			respondRedirect(t, second, redirected)

			third := fx.next(t)
			if !redirected.Equal(third.env.URI()) {
				t.Errorf("redirected Request-URI = %v, want %v", third.env.URI(), redirected)
			}
			if got := countRegAuthHdrs(third); got != 0 {
				t.Errorf("first redirected request credential headers = %d, want 0", got)
			}
			respondBindingContacts(t, third, header.Contact{
				bindingContactAddr(opts.Contact, new("600")),
			}, 0)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			if approved.Load() == 0 {
				t.Error("allow target hook was not called, want approved target callback")
			}
			aor, _, registrar := testURIs()
			if looked, ok := mng.LookupRegistration(aor, registrar); !ok || looked != reg {
				t.Errorf("Manager.LookupRegistration(configured registrar) = (%v, %v), want same registration and true", looked, ok)
			}
		})
	})

	t.Run("loop denied and downgrade candidates end without send", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name       string
			target     func(*sip.URI) *sip.URI
			allow      bool
			secureAOR  bool
			wantStatus sip.ResponseStatus
			wantPolicy int32
		}{
			{
				name: "loop",
				target: func(registrar *sip.URI) *sip.URI {
					return registrar
				},
				allow:      true,
				wantStatus: sip.ResponseStatusMovedTemporarily,
			},
			{
				name: "registrar userinfo",
				target: func(*sip.URI) *sip.URI {
					u, _ := sip.ParseURI("sip:user@registrar.example.test")
					return u
				},
				allow:      true,
				wantStatus: sip.ResponseStatusMovedTemporarily,
			},
			{
				name: "denied",
				target: func(*sip.URI) *sip.URI {
					u, _ := sip.ParseURI("sip:denied.example.test")
					return u
				},
				allow:      false,
				wantStatus: sip.ResponseStatusMovedTemporarily,
				wantPolicy: 1,
			},
			{
				name: "SIPS downgrade",
				target: func(*sip.URI) *sip.URI {
					u, _ := sip.ParseURI("sip:plain.example.test")
					return u
				},
				allow:      true,
				secureAOR:  true,
				wantStatus: sip.ResponseStatusMovedTemporarily,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					opts := validOpts()
					if tt.secureAOR {
						opts.Registrar.Secured = true
					}
					var policyCalls atomic.Int32
					opts.RedirectPolicy = &RedirectPolicy{
						AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
							policyCalls.Add(1)
							return tt.allow, nil
						},
					}
					reg := newTestReg(t, fx, opts)
					done := startAsync(t.Context(), reg)
					first := fx.next(t)
					respondRedirect(t, first, tt.target(opts.Registrar))
					got := awaitStart(t, done)
					if got.err != nil {
						t.Fatalf("Registration.Start() error = %v, want nil ordinary final redirect", got.err)
					}
					if got.res == nil || got.res.Status() != tt.wantStatus {
						t.Errorf("Registration.Start() response = %+v, want final %v", got.res, tt.wantStatus)
					}
					fx.quiet(t, "after unusable redirect candidate")
					if got := policyCalls.Load(); got != tt.wantPolicy {
						t.Errorf("AllowTarget calls = %d, want %d", got, tt.wantPolicy)
					}
				})
			})
		}
	})

	t.Run("SIPS leg does not fall back to queued SIP sibling", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixtureWithMetadata(t, secureTransportLocator{}, sip.UDPMetadata(), sip.TLSMetadata())
			secure, err := sip.ParseURI("sips:secure-redirect.example.test")
			if err != nil {
				t.Fatalf("sip.ParseURI(secure) error = %v, want nil", err)
			}
			plain, err := sip.ParseURI("sip:plain-sibling.example.test")
			if err != nil {
				t.Fatalf("sip.ParseURI(plain) error = %v, want nil", err)
			}
			var offered []*sip.URI
			opts := validOpts()
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					offered = append(offered, target.Clone().(*sip.URI))
					return true, nil
				},
			}
			reg := newTestReg(t, fx, opts)

			done := startAsync(t.Context(), reg)
			initialWire := fx.next(t)
			if initialWire.env.URI().(*sip.URI).Secured {
				t.Fatal("initial REGISTER uses SIPS, want SIP upgrade scenario")
			}
			respondWithHdrs(t, initialWire, sip.ResponseStatusMovedTemporarily, header.Contact{
				{URI: secure},
				{URI: plain},
			})

			secureWire := fx.next(t)
			secureURI, ok := secureWire.env.URI().(*sip.URI)
			if !ok || !secure.Equal(secureURI) {
				t.Fatalf("redirected Request-URI = %v, want %v", secureWire.env.URI(), secure)
			}
			if got := secureWire.env.Transport(); !got.Secured() {
				t.Errorf("secure redirect transport = %+v, want secured metadata", got)
			}
			respond(t, secureWire, sip.ResponseStatusForbidden)

			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil ordinary final 403", got.err)
			}
			if got.res == nil || got.res.Status() != sip.ResponseStatusForbidden {
				t.Errorf("Registration.Start() response = %+v, want final 403", got.res)
			}
			if len(offered) != 1 || !secure.Equal(offered[0]) {
				t.Errorf("AllowTarget targets = %v, want only %v", offered, secure)
			}
			fx.quiet(t, "after SIPS redirect local failure")
		})
	})

	t.Run("saved address is preferred then resolved again on failure", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name          string
			shortDeadline bool
		}{
			{name: "503"},
			{name: "short manual deadline", shortDeadline: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					oldAddr := netip.MustParseAddrPort("127.0.0.1:5061")
					newAddr := netip.MustParseAddrPort("127.0.0.1:5062")
					locator := newMutableHostLocator(oldAddr)
					fx := newWireFixture(t, locator)
					redirected, err := sip.ParseURI("sip:redirected.example.test")
					if err != nil {
						t.Fatalf("sip.ParseURI() error = %v, want nil", err)
					}
					opts := validOpts()
					opts.Binding.ManualRefresh = true
					opts.RedirectPolicy = &RedirectPolicy{
						AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
							return target.Equal(redirected), nil
						},
					}
					reg := newTestReg(t, fx, opts)
					initial := reg.Bindings()[0]

					started := startAsync(t.Context(), reg)
					initialWire := fx.next(t)
					respondRedirect(t, initialWire, redirected)
					redirectedWire := fx.next(t)
					if !redirected.Equal(redirectedWire.env.URI()) {
						t.Fatalf("redirected Request-URI = %v, want %v", redirectedWire.env.URI(), redirected)
					}
					respondBindingContacts(t, redirectedWire, header.Contact{
						bindingContactAddr(opts.Contact, new("120")),
					}, 0)
					if got := awaitStart(t, started); got.err != nil {
						t.Fatalf("Registration.Start() error = %v, want nil", got.err)
					}
					locator.resolved.Store(newAddr)

					type refreshResult struct {
						wire wireRequest
						done <-chan bindingControlResult
					}
					refresh := func(ctx context.Context) refreshResult {
						done := runBindingControl(ctx, func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
							res, err := initial.Refresh(ctx)
							return initial, res, err
						})
						wire := fx.next(t)
						if !redirected.Equal(wire.env.URI()) {
							t.Fatalf("Binding.Refresh() Request-URI = %v, want redirected target %v", wire.env.URI(), redirected)
						}
						return refreshResult{wire: wire, done: done}
					}

					if tt.shortDeadline {
						preCtx, preCancel := context.WithCancel(t.Context())
						preCancel()
						if _, err := initial.Refresh(preCtx); !errors.Is(err, context.Canceled) {
							t.Fatalf("Binding.Refresh(already canceled) error = %v, want context canceled", err)
						}
						fx.quiet(t, "after already-canceled refresh")

						refreshCtx, cancelRefresh := context.WithTimeout(t.Context(), 100*time.Millisecond)
						defer cancelRefresh()
						first := refresh(refreshCtx)
						if got := first.wire.env.RemoteAddr(); got != oldAddr {
							t.Errorf("first Binding.Refresh() remote addr = %v, want saved next hop %v", got, oldAddr)
						}
						firstResult := awaitBindingControl(t, first.done)
						if !errors.Is(firstResult.err, context.DeadlineExceeded) {
							t.Fatalf("first Binding.Refresh() error = %v, want context deadline", firstResult.err)
						}

						time.Sleep(sip.TimingConfig{}.TimeF() + time.Second)
						synctest.Wait()
						for {
							select {
							case extra := <-fx.out:
								if extra.env.Message().Method != sip.RequestMethodRegister {
									t.Fatalf("unexpected retransmission method %v", extra.env.Message().Method)
								}
							default:
								goto drainedRetransmissions
							}
						}
					} else {
						first := refresh(t.Context())
						if got := first.wire.env.RemoteAddr(); got != oldAddr {
							t.Errorf("first Binding.Refresh() remote addr = %v, want saved next hop %v", got, oldAddr)
						}
						respond(t, first.wire, sip.ResponseStatusServiceUnavailable)
						firstResult := awaitBindingControl(t, first.done)
						if firstResult.err != nil {
							t.Fatalf("first Binding.Refresh() error = %v, want ordinary 503 outcome", firstResult.err)
						}
						if firstResult.res == nil || firstResult.res.Status() != sip.ResponseStatusServiceUnavailable {
							t.Fatalf("first Binding.Refresh() response = %+v, want final 503", firstResult.res)
						}
					}

				drainedRetransmissions:
					second := refresh(t.Context())
					if got := second.wire.env.RemoteAddr(); got != newAddr {
						t.Errorf("second Binding.Refresh() remote addr = %v, want newly resolved next hop %v", got, newAddr)
					}
					respondBindingContacts(t, second.wire, header.Contact{
						bindingContactAddr(opts.Contact, new("120")),
					}, 0)
					secondResult := awaitBindingControl(t, second.done)
					if secondResult.err != nil {
						t.Fatalf("second Binding.Refresh() error = %v, want nil", secondResult.err)
					}
				})
			})
		}
	})

	t.Run("failed retarget does not scope later authentication", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			auth := new(regAuthenticator)
			fx := newWireFixture(t, nil)
			redirected, err := sip.ParseURI("sip:unconfirmed.example.test")
			if err != nil {
				t.Fatalf("sip.ParseURI() error = %v, want nil", err)
			}
			opts := validOpts()
			opts.Authenticator = auth
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					return target.Equal(redirected), nil
				},
			}
			reg := newTestReg(t, fx, opts)

			done := startAsync(t.Context(), reg)
			initialWire := fx.next(t)
			respondRedirect(t, initialWire, redirected)
			redirectedWire := fx.next(t)
			assertNextLogicalRegister(t, initialWire, redirectedWire)
			if got := countRegAuthHdrs(redirectedWire); got != 0 {
				t.Errorf("first redirected request credential headers = %d, want 0", got)
			}
			_, proxy := regChals()
			respondWithHdrs(t, redirectedWire, sip.ResponseStatusProxyAuthenticationRequired, proxy)
			authenticatedWire := fx.next(t)
			assertNextLogicalRegister(t, redirectedWire, authenticatedWire)
			assertRegAuthHdrs(t, authenticatedWire, 0, 1)
			respond(t, authenticatedWire, sip.ResponseStatusForbidden)
			first := awaitStart(t, done)
			if first.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil ordinary final 403", first.err)
			}
			if first.res == nil || first.res.Status() != sip.ResponseStatusForbidden {
				t.Errorf("Registration.Start() response = %+v, want final 403", first.res)
			}

			_, contact, registrar := testURIs()
			type exchangeResult struct {
				sent *sip.RequestEnvelope
				res  *sip.ResponseEnvelope
				err  error
			}
			secondDone := make(chan exchangeResult, 1)
			go func() {
				sent, res, err := reg.exchange(t.Context(), reg.Bindings()[0], []contactChange{{cnt: contact, ttl: 10 * time.Minute}})
				secondDone <- exchangeResult{sent: sent, res: res, err: err}
			}()

			secondInitial := fx.next(t)
			if !registrar.Equal(secondInitial.env.URI()) {
				t.Errorf("later exchange Request-URI = %v, want configured registrar %v", secondInitial.env.URI(), registrar)
			}
			if got := countRegAuthHdrs(secondInitial); got != 0 {
				t.Errorf("later initial request credential headers = %d, want 0", got)
			}
			respondMinExpires(t, secondInitial, 900*time.Second)
			intervalRetry := fx.next(t)
			assertNextLogicalRegister(t, secondInitial, intervalRetry)
			if got := countRegAuthHdrs(intervalRetry); got != 0 {
				t.Errorf("later interval retry credential headers = %d, want 0 before its own challenge", got)
			}
			respond(t, intervalRetry, sip.ResponseStatusOK)
			select {
			case second := <-secondDone:
				if second.err != nil {
					t.Fatalf("second Registration.exchange() error = %v, want nil", second.err)
				}
			case <-time.After(wireAttemptTimeout):
				t.Fatal("second Registration.exchange() did not return")
			}
		})
	})
}

func TestRegistration_StartManaged_CanceledTransaction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout bool
	}{
		{name: "final response completes transaction"},
		{name: "timer F terminates transaction", timeout: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				reg := newTestReg(t, fx, validOpts())
				var mng Manager
				if err := mng.TrackRegistration(reg); err != nil {
					t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				done := startManagedAsync(ctx, reg)
				wire := fx.next(t)
				cancel()
				got := awaitStart(t, done)
				if got.err == nil {
					t.Fatal("Registration.startManaged() after transaction cancellation error = nil, want cancellation")
				}
				if !errors.Is(got.err, context.Canceled) {
					t.Errorf("Registration.startManaged() after transaction cancellation error = %v, want context.Canceled", got.err)
				}

				aor, _, registrar := testURIs()
				if looked, ok := mng.LookupRegistration(aor, registrar); ok || looked != nil {
					t.Errorf("Manager.LookupRegistration(canceled registration) = (%v, %v), want nil and false immediately", looked, ok)
				}

				replacement := newTestReg(t, fx, validOpts())
				if err := mng.TrackRegistration(replacement); err == nil {
					t.Fatal("Manager.TrackRegistration(replacement before drain) error = nil, want conflict")
				} else if !errclass.IsConflict(err) {
					t.Errorf("Manager.TrackRegistration(replacement before drain) error = %v, want conflict class", err)
				}

				seq, branch := logicalReqIdent(t, wire)
				if tt.timeout {
					time.Sleep(sip.TimingConfig{}.TimeF() + time.Second)
				} else {
					respond(t, wire, sip.ResponseStatusForbidden)
				}
				synctest.Wait()

				for {
					select {
					case extra := <-fx.out:
						if extra.env.Message().Method != sip.RequestMethodRegister {
							t.Fatalf("unexpected wire method %v after canceled REGISTER", extra.env.Message().Method)
						}
						gotSeq, gotBranch := logicalReqIdent(t, extra)
						if gotSeq != seq || gotBranch != branch {
							t.Fatalf("retransmission identity CSeq/branch = %d/%q, want unchanged %d/%q", gotSeq, gotBranch, seq, branch)
						}
					default:
						goto drainedWire
					}
				}

			drainedWire:
				if err := mng.TrackRegistration(replacement); err != nil {
					t.Fatalf("Manager.TrackRegistration(replacement after drain) error = %v, want nil", err)
				}
			})
		})
	}

	t.Run("startup deadline keeps key until Timer F", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return fx.captureSend(ctx, req)
			}
			reg := newTestReg(t, fx, validOpts())
			var mng Manager
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := startManagedAsync(ctx, reg)
			wire := fx.next(t)
			seq, branch := logicalReqIdent(t, wire)
			got := awaitStart(t, done)
			if !errors.Is(got.err, context.DeadlineExceeded) {
				t.Fatalf("Registration.startManaged() error = %v, want context deadline", got.err)
			}

			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			replacement := newTestReg(t, fx, validOpts())
			if err := mng.TrackRegistration(replacement); err == nil {
				t.Fatal("Manager.TrackRegistration(replacement before Timer F) error = nil, want conflict")
			} else if !errclass.IsConflict(err) {
				t.Fatalf("Manager.TrackRegistration(replacement before Timer F) error = %v, want conflict class", err)
			}

			retransmission := fx.next(t)
			gotSeq, gotBranch := logicalReqIdent(t, retransmission)
			if gotSeq != seq || gotBranch != branch {
				t.Fatalf("retransmission identity CSeq/branch = %d/%q, want unchanged %d/%q", gotSeq, gotBranch, seq, branch)
			}

			time.Sleep(sip.TimingConfig{}.TimeF() + time.Second)
			synctest.Wait()
			for {
				select {
				case extra := <-fx.out:
					gotSeq, gotBranch := logicalReqIdent(t, extra)
					if gotSeq != seq || gotBranch != branch {
						t.Fatalf("late retransmission identity CSeq/branch = %d/%q, want unchanged %d/%q", gotSeq, gotBranch, seq, branch)
					}
				default:
					goto drainedWire
				}
			}

		drainedWire:
			if err := mng.TrackRegistration(replacement); err != nil {
				t.Fatalf("Manager.TrackRegistration(replacement after Timer F) error = %v, want nil", err)
			}
		})
	})

	t.Run("blocked retransmission cannot delay Timer F", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			retransmissionEntered := make(chan struct{})
			testUnblock := make(chan struct{})
			defer close(testUnblock)
			var writes atomic.Int32
			var entered atomic.Bool
			fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
				if writes.Add(1) == 1 {
					return fx.captureSend(ctx, req)
				}
				if entered.CompareAndSwap(false, true) {
					close(retransmissionEntered)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-testUnblock:
					return fx.captureSend(ctx, req)
				}
			}
			reg := newTestReg(t, fx, validOpts())
			var mng Manager
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := startManagedAsync(ctx, reg)
			_ = fx.next(t)
			got := awaitStart(t, done)
			if !errors.Is(got.err, context.DeadlineExceeded) {
				t.Fatalf("Registration.startManaged() error = %v, want context deadline", got.err)
			}

			time.Sleep(400 * time.Millisecond)
			synctest.Wait()
			select {
			case <-retransmissionEntered:
			default:
				t.Fatal("retransmission write was not entered after Timer E")
			}
			replacement := newTestReg(t, fx, validOpts())
			if err := mng.TrackRegistration(replacement); err == nil {
				t.Fatal("Manager.TrackRegistration(replacement before Timer F) error = nil, want conflict")
			} else if !errclass.IsConflict(err) {
				t.Fatalf("Manager.TrackRegistration(replacement before Timer F) error = %v, want conflict class", err)
			}

			time.Sleep(sip.TimingConfig{}.TimeF() - 500*time.Millisecond)
			synctest.Wait()
			if err := mng.TrackRegistration(replacement); err != nil {
				t.Fatalf("Manager.TrackRegistration(replacement after Timer F) error = %v, want nil", err)
			}
		})
	})
}

func TestBinding_RemembersLateRegistrar(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		redirected, err := sip.ParseURI("sip:redirected.example.test")
		if err != nil {
			t.Fatalf("sip.ParseURI() error = %v, want nil", err)
		}
		opts := validOpts()
		opts.RedirectPolicy = &RedirectPolicy{
			AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
				return target.Equal(redirected), nil
			},
		}
		reg := newTestReg(t, fx, opts)
		bnd := initialBinding(t, reg)

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		type exchangeOutcome struct {
			sent *sip.RequestEnvelope
			res  *sip.ResponseEnvelope
			err  error
		}
		exchangeDone := make(chan exchangeOutcome, 1)
		go func() {
			sent, res, err := reg.exchange(ctx, bnd, []contactChange{{
				cnt: cloneRegURI(bnd.snap.Contact),
				ttl: bnd.opts.TTL,
			}})
			exchangeDone <- exchangeOutcome{sent: sent, res: res, err: err}
		}()

		initialWire := fx.next(t)
		respondRedirect(t, initialWire, redirected)
		redirectedWire := fx.next(t)
		if !redirected.Equal(redirectedWire.env.URI()) {
			t.Fatalf("redirected Request-URI = %v, want %v", redirectedWire.env.URI(), redirected)
		}

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		var outcome exchangeOutcome
		select {
		case outcome = <-exchangeDone:
		default:
			t.Fatal("exchange did not return at its bounded deadline")
		}
		if !errors.Is(outcome.err, context.DeadlineExceeded) {
			t.Fatalf("Registration.exchange() error = %v, want context deadline", outcome.err)
		}
		if outcome.res == nil || outcome.res.Status() != sip.ResponseStatusMovedTemporarily {
			t.Fatalf("Registration.exchange() response = %+v, want earlier 302", outcome.res)
		}
		attempt := lastReqAttemptErr(outcome.err, nil)
		if attempt == nil || attempt.Transaction == nil {
			t.Fatal("Registration.exchange() error has no redirected request attempt transaction")
		}

		respond(t, redirectedWire, sip.ResponseStatusOK)
		synctest.Wait()
		if finTxRes(attempt.Transaction) == nil {
			t.Fatal("late 200 was not recorded by the redirected transaction")
		}

		commitInput := outcome.err
		localCanceled := ctx.Err() != nil
		if localCanceled {
			commitInput = errors.JoinWrap(outcome.err, ctxErr(ctx))
		}
		reg.mu.Lock()
		commitErr := reg.commitBindLocked(bnd, outcome.sent, outcome.res, commitInput, resObservedAt(outcome.res), nil, false, localCanceled)
		target := cloneRegURI(bnd.route.trgt)
		reg.mu.Unlock()
		if !errors.Is(commitErr, context.DeadlineExceeded) {
			t.Fatalf("Registration.commitBindLocked() error = %v, want context deadline", commitErr)
		}
		if !redirected.Equal(target) {
			t.Fatalf("binding route target = %v, want late registrar %v", target, redirected)
		}
	})
}

type mutableHostLocator struct {
	resolved atomic.Value
}

func newMutableHostLocator(addr netip.AddrPort) *mutableHostLocator {
	locator := new(mutableHostLocator)
	locator.resolved.Store(addr)
	return locator
}

func (l *mutableHostLocator) LookupRequestAddrs(
	_ context.Context,
	target *sip.URI,
	_ ...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(yield func(sip.ResolvedAddr) bool) {
		addr, _ := l.resolved.Load().(netip.AddrPort)
		if ip := target.Addr.IP(); ip != nil {
			nip, ok := netip.AddrFromSlice(ip)
			port, hasPort := target.Addr.Port()
			if !ok || !hasPort {
				return
			}
			addr = netip.AddrPortFrom(nip.Unmap(), port)
		}
		yield(sip.ResolvedAddr{Transport: sip.UDPMetadata().Proto, Addr: addr})
	}
}

type secureTransportLocator struct{}

func (secureTransportLocator) LookupRequestAddrs(
	_ context.Context,
	target *sip.URI,
	_ ...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(yield func(sip.ResolvedAddr) bool) {
		proto := sip.UDPMetadata().Proto
		if target.Secured {
			proto = sip.TLSMetadata().Proto
		}
		yield(sip.ResolvedAddr{Transport: proto, Addr: wirePeerAddr})
	}
}

type emptyLocator struct{}

func (emptyLocator) LookupRequestAddrs(
	context.Context,
	*sip.URI,
	...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(func(sip.ResolvedAddr) bool) {}
}
