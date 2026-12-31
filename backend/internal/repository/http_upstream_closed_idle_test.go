//go:build unit

package repository

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type idleConnTestTransport struct {
	calls          int
	recoverOnRetry bool
	err            error
}

func (t *idleConnTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls++
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	if t.recoverOnRetry && t.calls > 1 {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	}
	return nil, t.err
}

func TestClosedIdleConnectionRetriesOnlySafeReads(t *testing.T) {
	closed := errors.New("http: server closed idle connection")
	for _, tc := range []struct {
		method, body   string
		err            error
		recoverOnRetry bool
		want           int
	}{
		{"GET", "", closed, true, 2},
		{"HEAD", "", closed, true, 2},
		{"GET", "", closed, false, 2},
		{"GET", "payload", closed, false, 1},
		{"POST", "payload", closed, false, 1},
		{"POST", "", closed, false, 1},
		{"GET", "", io.ErrUnexpectedEOF, false, 1},
	} {
		tr := &idleConnTestTransport{recoverOnRetry: tc.recoverOnRetry, err: tc.err}
		req, err := http.NewRequestWithContext(context.Background(), tc.method, "https://upstream.invalid/", strings.NewReader(tc.body))
		require.NoError(t, err)
		resp, err := doUpstreamRequest(&http.Client{Transport: tr}, req)
		require.Equal(t, tc.want, tr.calls, tc.method)
		if tc.recoverOnRetry {
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		} else {
			require.ErrorIs(t, err, tc.err)
		}
	}
}
