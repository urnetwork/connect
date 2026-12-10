package connect

import (
	"errors"
	"fmt"
	"net/url"
)

// The url of a request as a log line prints it: the scheme and the host, never
// the path, the query or the user info. A space's env secret is the first
// segment of every api and platform path (sdk ServiceUrl), and paths and
// queries carry ids and anything else a caller put there (owner, 2026-12-08:
// "Make no logs true - logs should not include unhashed ids").
func logRequestUrl(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// logRequestUrl of a url's text. A text that does not parse prints as a
// marker, never as written.
func logRequestUrlText(rawUrl string) string {
	u, err := url.Parse(rawUrl)
	if err != nil {
		return "[url]"
	}
	return logRequestUrl(u)
}

// err as a log line prints it: without the request url that a *url.Error
// quotes whole.
func logRequestErr(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}
