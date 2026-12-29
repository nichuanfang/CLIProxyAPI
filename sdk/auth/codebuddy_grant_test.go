package auth_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	codebuddyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codebuddy"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodeBuddySharedProviderRegistration(t *testing.T) {
	provider, ok := sdkauth.LookupOAuthProvider("codebuddy")
	if !ok || provider.RefreshFamily != "codebuddy" {
		t.Fatalf("CodeBuddy refresh provider is not registered: %+v", provider)
	}
	if got := sdkauth.OAuthSessionProvider(" CodeBuddy "); got != "codebuddy" {
		t.Fatalf("OAuthSessionProvider() = %q", got)
	}
	if sdkauth.IsBrowserSession("codebuddy") {
		t.Fatal("device authentication must not accept browser callbacks")
	}
	if lead := coreauth.ProviderRefreshLead("codebuddy", nil); lead == nil || *lead != 24*time.Hour {
		t.Fatalf("CodeBuddy refresh lead = %v", lead)
	}
	manager := sdkauth.NewDefaultManager(nil)
	_, _, err := manager.Login(t.Context(), "codebuddy", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "configuration is required") {
		t.Fatalf("default manager did not dispatch CodeBuddy login: %v", err)
	}
	missing := &coreauth.Auth{Provider: "codebuddy"}
	if got := sdkauth.BuiltInRefreshReason(missing); got != "missing_refresh_token" {
		t.Fatalf("missing grant reason = %q", got)
	}
}

func TestCodeBuddySharedFileMetadata(t *testing.T) {
	for _, baseURL := range []string{"", "https://codebuddy.example.test"} {
		t.Run(baseURL, func(t *testing.T) {
			auth := &coreauth.Auth{
				Provider: "codebuddy",
				Metadata: map[string]any{"type": "codebuddy", "base_url": baseURL},
			}
			if err := sdkauth.ApplyOAuthFileMetadata(auth, auth.Metadata, false); err != nil {
				t.Fatal(err)
			}
			want := baseURL
			if want == "" {
				want = codebuddyauth.DefaultBaseURL
			}
			if got := auth.Attributes["base_url"]; got != want {
				t.Fatalf("projected base URL = %q, want %q", got, want)
			}
		})
	}
}

func TestCodeBuddySharedCredentialRefresh(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v2/plugin/auth/token/refresh" || r.Header.Get("X-Refresh-Token") != "old-refresh" {
			t.Errorf("unexpected refresh request: path=%s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"accessToken": "new", "refreshToken": "new-refresh", "expiresIn": 7200},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	originalStorage := &codebuddyauth.TokenStorage{AccessToken: "old", RefreshToken: "old-refresh", Type: "codebuddy"}
	auth := &coreauth.Auth{
		Provider: "codebuddy",
		Metadata: map[string]any{
			"type": "codebuddy", "access_token": "old",
			"refresh_token": "old-refresh", "base_url": server.URL,
		},
		Storage: originalStorage,
	}
	result, err := sdkauth.RefreshCredential(t.Context(), nil, auth, server.Client())
	if err != nil || !result.Acquired || result.Auth != auth || result.UnsupportedReason != "" {
		t.Fatalf("refresh failed: acquired=%t unsupported=%q err=%v", result.Acquired, result.UnsupportedReason, err)
	}
	if calls != 1 || auth.Metadata["access_token"] != "new" || auth.Metadata["refresh_token"] != "new-refresh" {
		t.Fatal("shared refresh did not rotate both tokens exactly once")
	}
	if auth.Metadata["refresh_interval_seconds"] != 5760 || auth.Metadata["expired"] == "" || auth.LastRefreshedAt.IsZero() {
		t.Fatal("shared refresh did not preserve lifetime metadata")
	}
	storage, ok := auth.Storage.(*codebuddyauth.TokenStorage)
	if !ok || storage == originalStorage || storage.AccessToken != "new" || originalStorage.AccessToken != "old" {
		t.Fatal("shared refresh must isolate token storage from the live credential")
	}
	if auth.Attributes["base_url"] != server.URL {
		t.Fatal("metadata-only credential lost its refresh endpoint")
	}
}
