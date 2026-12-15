package useragent

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// inviteContact returns the single Contact URI an outgoing INVITE
// carries: the configured contact when set, otherwise the address of
// record. The chosen address must be one the peer can reach — an
// application whose AOR does not route directly to this agent must
// configure [Options.Contact] explicitly, because the fallback never
// infers a routable address from a wildcard listener, the remote
// address, or an ephemeral outbound socket. Each call returns a detached
// clone, so mutating it cannot affect the user agent or later builds.
func (ua *UserAgent) inviteContact() *sip.URI {
	if ua.opts.Contact != nil {
		return ua.opts.Contact.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete type
	}
	return ua.opts.AOR.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete type
}

// buildInviteReq builds the initial INVITE an outgoing invite
// operation sends toward target. The request carries the user agent's
// address of record as From and the target as Request-URI and To; it
// always requests RPort and stamps exactly one Contact selected by
// [UserAgent.inviteContact]. The offer is normalized through
// [normalizeBody]: its payload is detached before any asynchronous work,
// a nonempty payload requires a valid media type, and no body content is
// ever synthesized — an empty offer produces an offerless INVITE.
//
// Unlike the standalone contract — OPTIONS carries the configured
// contact and MESSAGE never does — an INVITE always carries exactly one
// Contact so in-dialog requests can route back to this agent.
func (ua *UserAgent) buildInviteReq(target sip.AnyURI, offer Body) (*sip.RequestEnvelope, error) {
	if util.IsNil(target) || !target.IsValid() {
		return nil, errors.Wrap(NewInvalidRequestError("invalid target URI %q", target))
	}

	opts, err := normalizeBody(offer)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	hdrs := make(sip.Headers).Set(header.Contact{{URI: ua.inviteContact()}})
	if opts.ContentType != nil {
		hdrs.Set(opts.ContentType)
	}
	req, err := sip.NewRequest(
		sip.RequestMethodInvite,
		target.Clone(),
		ua.opts.AOR.Clone(),
		target.Clone(),
		sip.RequestOptions{
			RPort:   true,
			Headers: hdrs,
			Body:    opts.Body,
		},
	)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return sip.NewRequestEnvelope(req), nil
}
