package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/NovelAI/luns/core/api"
)

// statusErr is a non-2xx API response.
type statusErr struct {
	code int
	e    *api.Error
}

func (s *statusErr) Error() string { return s.e.Error() }
func (s *statusErr) Unwrap() error { return s.e }

func kindForCode(code int) api.ErrorKind {
	switch {
	case code == http.StatusUnauthorized:
		return api.ErrAuth
	case code == http.StatusForbidden:
		return api.ErrForbidden
	case code == http.StatusNotFound:
		return api.ErrNotFound
	case code == http.StatusConflict:
		return api.ErrConflict
	case code == http.StatusBadRequest || code == http.StatusUnprocessableEntity:
		return api.ErrInvalid
	default:
		return api.ErrServer
	}
}

// responseError reads a failed response body into a statusErr.
func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var st struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	msg := ""
	if json.Unmarshal(body, &st) == nil && st.Message != "" {
		msg = st.Message
	} else {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = resp.Status
	}
	return &statusErr{code: resp.StatusCode, e: &api.Error{Kind: kindForCode(resp.StatusCode), Message: fmt.Sprintf("%s (HTTP %d)", msg, resp.StatusCode)}}
}

func httpCode(err error) int {
	var se *statusErr
	if errors.As(err, &se) {
		return se.code
	}
	var ae apierrors.APIStatus
	if errors.As(err, &ae) {
		return int(ae.Status().Code)
	}
	return 0
}

// classify converts any error into an api.Error.
func classify(err error) *api.Error {
	if err == nil {
		return nil
	}
	var auth *authError
	if errors.As(err, &auth) {
		return auth.err
	}
	var se *statusErr
	if errors.As(err, &se) {
		return se.e
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		s := st.Status()
		return &api.Error{Kind: kindForCode(int(s.Code)), Message: s.Message}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &api.Error{Kind: api.ErrUnreachable, Message: "request timed out: " + err.Error()}
	}
	var ne net.Error
	var ue *url.Error
	var oe *net.OpError
	if errors.As(err, &ne) || errors.As(err, &ue) || errors.As(err, &oe) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return &api.Error{Kind: api.ErrUnreachable, Message: err.Error()}
	}
	return &api.Error{Kind: api.ErrInternal, Message: err.Error()}
}
