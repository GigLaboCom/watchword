package gateway

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// socketAddr matches the peer address in errors of the net package, such as
// "dial tcp 192.0.2.1:443: connect: connection refused".
var socketAddr = regexp.MustCompile(`\b(dial|read|write) ((?:tcp|udp)[46]?) \S+: `)

// hideAddress removes the addresses of the given URLs from a text that goes
// to the client: where a server lives is known to the gateway only. The log
// keeps the full text. Names without a dot (localhost, a Docker service) say
// nothing about the server and are left alone.
func hideAddress(text string, urls ...string) string {
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		text = strings.ReplaceAll(text, raw, "<upstream url>")
		u, err := url.Parse(raw)
		if err != nil || !strings.ContainsAny(u.Hostname(), ".:") {
			continue
		}
		host := regexp.MustCompile(`(?i)(?:https?://)?\[?\b` + regexp.QuoteMeta(u.Hostname()) + `\b\]?(?::\d+)?`)
		text = host.ReplaceAllString(text, "<upstream host>")
	}
	return socketAddr.ReplaceAllString(text, "$1 $2: ")
}

// withoutURL is the text of a failed request without its URL. A presigned
// URL is a credential, and url.Error quotes it in full.
func withoutURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}
