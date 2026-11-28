// Package grammar provides ABNF-based parsing and validation utilities for SIP protocol elements.
// It includes functions for parsing and validating SIP tokens, hosts, URIs, telephone numbers,
// and other grammar constructs defined in RFC 3261 and RFC 3966.
package grammar

import (
	"strconv"
	"strings"

	"github.com/ghettovoice/abnf"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/grammar/rfc3261"
	"github.com/ghettovoice/gosip/internal/grammar/rfc3966"
)

func init() {
	// abnf.NodesCap = 1000
	abnf.EnableNodeCache(10 * 1024)
}

type Error string

func (e Error) Error() string { return string(e) }
func (Error) Grammar() bool   { return true }

const (
	ErrNodeNotFound   Error = "ABNF node not found"
	ErrUnexpectedNode Error = "unexpected ABNF node"
)

func newNodeNotFoundErr(args ...any) error {
	return errors.Prefix(ErrNodeNotFound, args...)
}

// MustGetNode returns a pointer to the ABNF node with the given key.
func MustGetNode(n *abnf.Node, k string) *abnf.Node {
	sn, ok := n.GetNode(k)
	if !ok {
		panic(errors.Wrap(newNodeNotFoundErr("node %q doesn't has child with key %q", n.Key, k)))
	}
	return sn
}

func IsToken[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	if err := rfc3261.Rules().Token(cloneInput(s), ns); err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}

func IsHost[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	if err := rfc3261.Rules().Host(cloneInput(s), ns); err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}

func IsQuoted[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	if err := rfc3261.Rules().QuotedString(cloneInput(s), ns); err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}

func Quote(s string) string {
	return strconv.Quote(s)
}

func Unquote(s string) string {
	qs, err := strconv.Unquote(s)
	if err != nil {
		qs = s
	}
	return qs
}

func IsPhoneNumber[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	var err error
	if s[0] == '+' {
		err = rfc3966.Rules().GlobalNumberDigits(cloneInput(s), ns)
	} else {
		err = rfc3966.Rules().LocalNumberDigits(cloneInput(s), ns)
	}

	if err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}

func IsGlobalPhoneNumber[T ~string | ~[]byte](s T) bool {
	return IsPhoneNumber(s) && s[0] == '+'
}

var telSepReplacer = strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "")

// CleanPhoneNumber removes all visual separators.
func CleanPhoneNumber[T ~string | ~[]byte](s T) T {
	return T(telSepReplacer.Replace(string(s)))
}

func IsTelURIParamName[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	if err := rfc3966.Rules().Pname(cloneInput(s), ns); err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}

func IsUsername[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}

	ns := abnf.NewNodes()
	defer ns.Free()

	if err := rfc3261.Rules().User(cloneInput(s), ns); err != nil {
		return false
	}

	return ns.Best().Len() == len(s)
}
