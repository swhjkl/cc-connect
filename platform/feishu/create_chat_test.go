package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func TestCreateChatReturnsChatLevelSessionKey(t *testing.T) {
	code := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "token"})
		case r.URL.Path == "/open-apis/im/v1/chats" && r.Method == http.MethodPost:
			var req struct {
				Name       string   `json:"name"`
				Edit       string   `json:"edit_permission"`
				UserIDList []string `json:"user_id_list"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create chat request: %v", err)
			}
			if req.Name != "repo · 1234abcd" || len(req.UserIDList) != 1 || req.UserIDList[0] != "ou_owner" ||
				req.Edit != "all_members" || // the invited account must be able to rename the group
				r.URL.Query().Get("user_id_type") != "open_id" {
				t.Errorf("unexpected create chat request: %+v %s", req, r.URL.RawQuery)
			}
			writeJSON(t, w, map[string]any{"code": code, "msg": "no permission", "data": map[string]any{"chat_id": "oc_new"}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "lark",
		client:       lark.NewClient("app", "secret", lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
	}
	key, err := p.CreateChat(context.Background(), "repo · 1234abcd", []string{"ou_owner"})
	if err != nil || key != "lark:oc_new" {
		t.Fatalf("CreateChat() = %q, %v; want lark:oc_new", key, err)
	}
	// A message from the new group must extend the returned key, and the key
	// must lead back to the group.
	if member := "lark:oc_new:ou_owner"; !strings.HasPrefix(member, key+":") {
		t.Fatalf("group session key %q does not extend %q", member, key)
	}
	if rctx, err := p.ReconstructReplyCtx(key); err != nil || rctx.(replyContext).chatID != "oc_new" {
		t.Fatalf("ReconstructReplyCtx(%q) = %+v, %v", key, rctx, err)
	}

	code = 99991672
	if _, err := p.CreateChat(context.Background(), "repo · 1234abcd", []string{"ou_owner"}); err == nil ||
		!strings.Contains(err.Error(), "no permission") {
		t.Fatalf("permission failure not reported: %v", err)
	}
}
