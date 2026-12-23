package wire

import (
	"encoding/base64"
	"errors"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Link is a connection link. It contains the token, so it must never be logged.
type Link struct {
	Host  string
	Port  int
	Pin   [32]byte
	Token [32]byte
}

var (
	errLink   = errors.New("not a valid connection link")
	b64       = base64.RawURLEncoding.Strict()
	linkParts = regexp.MustCompile(`^ayusrv1://(?:\[([0-9A-Fa-f:.]+)\]|([0-9A-Za-z.-]+)):([1-9][0-9]{0,4})/([\w-]{43})/([\w-]{43})$`)
	dnsName   = regexp.MustCompile(`^(?:[0-9A-Za-z](?:[0-9A-Za-z-]{0,61}[0-9A-Za-z])?\.)*[A-Za-z](?:[0-9A-Za-z-]{0,61}[0-9A-Za-z])?$`)
	linkSpace = strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "")
)

func (l Link) String() string {
	host := l.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "ayusrv1://" + host + ":" + strconv.Itoa(l.Port) + "/" + EncodeKey(l.Pin) + "/" + EncodeKey(l.Token)
}

// NewLink checks the host and port, which come from the owner.
func NewLink(host string, port int, pin, token [32]byte) (Link, error) {
	l, err := ParseLink(Link{host, port, pin, token}.String())
	if err != nil || l.Host != host {
		return Link{}, errLink
	}
	return l, nil
}

func ParseLink(s string) (Link, error) {
	m := linkParts.FindStringSubmatch(linkSpace.Replace(s))
	if m == nil {
		return Link{}, errLink
	}
	l := Link{Host: m[1] + m[2]}
	if m[1] != "" {
		if a, err := netip.ParseAddr(l.Host); err != nil || !a.Is6() {
			return Link{}, errLink
		}
	} else if a, err := netip.ParseAddr(l.Host); (err != nil || !a.Is4()) && (len(l.Host) > 253 || !dnsName.MatchString(l.Host)) {
		return Link{}, errLink
	}
	var err error
	if l.Port, err = strconv.Atoi(m[3]); err != nil || l.Port > 65535 {
		return Link{}, errLink
	}
	var ok1, ok2 bool
	l.Pin, ok1 = DecodeKey(m[4])
	l.Token, ok2 = DecodeKey(m[5])
	if !ok1 || !ok2 {
		return Link{}, errLink
	}
	return l, nil
}

// EncodeKey writes a pin or token as in the link.
func EncodeKey(k [32]byte) string { return b64.EncodeToString(k[:]) }

func DecodeKey(s string) (k [32]byte, ok bool) {
	if len(s) != 43 || strings.ContainsAny(s, "\r\n") {
		return k, false
	}
	n, err := b64.Decode(k[:], []byte(s))
	return k, err == nil && n == 32
}
