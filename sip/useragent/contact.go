package useragent

import (
	"net/netip"
	"slices"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/uri"
)

func (ua *UserAgent) canDeriveContact() bool {
	if ua.aor.Secured {
		return false
	}
	liss := ua.opts.Listeners
	switch len(liss) {
	case 1:
	case 2:
		first, second := liss[0].Protocol.Canonic(), liss[1].Protocol.Canonic()
		if (first != protoUDP || second != protoTCP) && (first != protoTCP || second != protoUDP) {
			return false
		}
	default:
		return false
	}
	for _, tp := range ua.opts.Transports {
		meta := tp.Metadata()
		if meta.Secured() && slices.ContainsFunc(liss, func(lis ListenerConfig) bool { return lis.Protocol.Equal(meta.Proto) }) {
			return false
		}
	}
	return true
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
	var bound netip.AddrPort
	var first sip.TransportProto
	n := 0
	liss := ua.opts.Listeners
	for tp := range ua.elm.AllTransports() {
		meta := tp.Metadata()
		proto := meta.Proto.Canonic()
		for addr := range tp.ListenAddrs() {
			ip := addr.Addr().Unmap()
			if n == len(liss) || meta.Secured() || !ip.IsValid() || ip.IsUnspecified() ||
				ip.IsMulticast() || ip.Zone() != "" || addr.Port() == 0 {
				return nil
			}
			if !slices.ContainsFunc(liss, func(lis ListenerConfig) bool { return lis.Protocol.Equal(proto) }) {
				return nil
			}
			addr = netip.AddrPortFrom(ip, addr.Port())
			if n == 0 {
				bound, first = addr, proto
			} else if bound != addr || first == proto {
				return nil
			}
			n++
		}
	}
	if n != len(liss) {
		return nil
	}
	contact := &sip.URI{
		User: sip.MakeUserInfo(ua.aor.User.Username()),
		Addr: sip.MakeHostPortAddr(bound.Addr().String(), bound.Port()),
	}
	if n == 1 && first != protoUDP {
		contact.Params = uri.Values{"transport": {string(first.ToLower())}}
	}
	return contact
}
