// Package outbound applies the same redirect and error policy to HTTP providers.
package outbound

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

func Validate(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid HTTP(S) destination")
	}
	return nil
}

var errRedirect = errors.New("redirect blocked")

func Redirect(req *http.Request, via []*http.Request) error {
	origin := via[0].URL
	if len(via) >= 10 || req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		return errRedirect
	}
	return nil
}

// Transport errors can contain the full request URL, including credentials.
// Only return a fixed classification; never wrap the underlying error.
func Failure(err error) error {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return errors.New("request canceled")
	case errors.As(err, &ne) && ne.Timeout():
		return errors.New("request timed out")
	}
	if errors.Is(err, errRedirect) {
		return errRedirect
	}
	return errors.New("HTTP connection failed")
}
