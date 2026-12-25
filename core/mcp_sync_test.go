package core

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/imroc/req/v3"
)

func TestSyncRemoteMCPDeletesAllBeforeCreate(t *testing.T) {
	var calls []string
	client := req.C()
	client.GetTransport().WrapRoundTripFunc(func(http.RoundTripper) req.HttpRoundTripFunc {
		return func(r *http.Request) (*http.Response, error) {
			path, body := r.URL.Path, `{}`
			switch {
			case path == "/api/organizations":
				body = `[{"id":1,"uuid":"org","name":"x"}]`
			case r.Method == http.MethodDelete:
				calls = append(calls, "delete "+path[strings.LastIndex(path, "/")+1:])
			case r.Method == http.MethodPost && strings.HasSuffix(path, "/remote_servers"):
				calls = append(calls, "create")
				body = `{"uuid":"new"}`
			case strings.HasSuffix(path, "/remote_servers"):
				// "a" has the target URL: it must still be deleted, not reused.
				body = `[{"uuid":"a","url":"https://example.com/mcp"},{"uuid":"b","url":"https://other.test/mcp"}]`
			case strings.HasSuffix(path, "/mcp/start-auth/new"):
				calls = append(calls, "connect")
				body = `{"connected":true}`
			case strings.HasSuffix(path, "/tools"):
				body = `{"tools":[{"name":"t"}]}`
			case strings.HasSuffix(path, "/remote_servers_with_connection"):
				body = `[{"uuid":"new","connection_state":"connected"}]`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}
	})
	c := &Client{client: client}

	res, err := c.SyncRemoteMCP("mcp", "https://example.com/mcp", nil, MCPToolPermissions{})
	if err != nil {
		t.Fatalf("SyncRemoteMCP() error = %v", err)
	}
	if want := []string{"delete a", "delete b", "create", "connect"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if res.Deleted != 2 || res.ToolCount != 1 {
		t.Fatalf("result = %+v", res)
	}
}
