package useragent

import (
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/uri"
)

func (ua *UserAgent) canDeriveContact() bool {
	if ua.aor.Secured || len(ua.opts.Listeners) != 1 {
		return false
	}
	if len(ua.opts.Transports) == 0 {
		return true // options already validated against the default UDP transport
	}
	proto := ua.opts.Listeners[0].Protocol.Canonic()
	for _, tp := range ua.opts.Transports {
		meta := tp.Metadata()
		if meta.Proto.Canonic() == proto {
			return !meta.Secured()
		}
	}
	return false
}

func (ua *UserAgent) contactURI() *sip.URI {
	if ua.opts.Contact != nil {
		return ua.opts.Contact
	}
	return ua.derivedContact.Load()
}

func (ua *UserAgent) deriveContact() *sip.URI {
	if !ua.canDeriveContact() {
		return nil
	}

	lisProto := ua.opts.Listeners[0].Protocol.Canonic()
	var contact *sip.URI
	for tp := range ua.elm.AllTransports() {
		meta := tp.Metadata()
		proto := meta.Proto.Canonic()
		for addr := range tp.ListenAddrs() {
			ip := addr.Addr().Unmap()
			if contact != nil || proto != lisProto || meta.Secured() || !ip.IsValid() ||
				ip.IsUnspecified() || ip.IsMulticast() || ip.Zone() != "" || addr.Port() == 0 {
				return nil
			}
			contact = &sip.URI{
				User: sip.MakeUserInfo(ua.aor.User.Username()),
				Addr: sip.MakeHostPortAddr(ip.String(), addr.Port()),
			}
			if proto != "UDP" {
				contact.Params = uri.Values{"transport": {string(proto.ToLower())}}
			}
		}
	}
	return contact
}
