package mcpoauth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// callbackError marks safe, redacted user-facing errors produced while reading
// the pasted authorization callback URL.
type callbackError struct{ msg string }

func (e callbackError) Error() string { return e.msg }

func readCallback(ctx context.Context, input *os.File, authURL string, output io.Writer) (*auth.AuthorizationResult, error) {
	u, err := url.Parse(authURL)
	if err != nil || !isAllowedOAuthURL(u) {
		return nil, callbackError{"authorization URL must use HTTPS (HTTP is allowed on loopback)"}
	}
	state := u.Query().Get("state")
	if state == "" {
		return nil, callbackError{"authorization URL has no state"}
	}
	redirect, err := url.Parse(u.Query().Get("redirect_uri"))
	if err != nil || redirect.Host == "" {
		return nil, callbackError{"authorization URL has no redirect URI"}
	}

	// Closing the dedicated input descriptor interrupts a pending terminal or pipe read.
	stop := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stop()

	if _, err := fmt.Fprintf(output, "Open this URL in a browser to sign in:\n%s\nAfter authorizing, copy the final URL from the address bar, even if the page cannot be reached.\n", authURL); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(input)
	for {
		if _, err := io.WriteString(output, "Paste the final URL here: "); err != nil {
			return nil, err
		}
		scanned := scanner.Scan()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !scanned {
			if scanner.Err() != nil {
				return nil, callbackError{"cannot read final OAuth URL"}
			}
			return nil, callbackError{"no final OAuth URL provided"}
		}

		response, err := url.Parse(strings.TrimSpace(scanner.Text()))
		valid := err == nil &&
			response.Scheme == redirect.Scheme &&
			response.Host == redirect.Host &&
			response.Path == redirect.Path &&
			response.User == nil &&
			response.Fragment == "" &&
			response.Opaque == ""
		var q url.Values
		if valid {
			q, err = url.ParseQuery(response.RawQuery)
			valid = err == nil
		}
		if !valid || len(q["state"]) != 1 || q.Get("state") != state ||
			len(q["code"]) > 1 || len(q["iss"]) > 1 || len(q["error"]) > 1 ||
			(q.Get("code") == "" && q.Get("error") == "") {
			// Never echo pasted URLs: they contain authorization codes.
			if _, err := fmt.Fprintln(output, "URL does not match this sign-in. Copy the complete final URL and try again."); err != nil {
				return nil, err
			}
			continue
		}
		if q.Get("error") != "" {
			return nil, callbackError{"OAuth consent was denied"}
		}
		return &auth.AuthorizationResult{
			Code:  q.Get("code"),
			State: q.Get("state"),
			Iss:   q.Get("iss"),
		}, nil
	}
}

var _ error = callbackError{}

func isCallbackError(err error) bool {
	_, ok := errors.AsType[callbackError](err)
	return ok
}
