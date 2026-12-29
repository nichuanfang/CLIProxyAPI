package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	codebuddyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codebuddy"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// RefreshCodeBuddy rotates a device grant using the caller's acquisition client.
func RefreshCodeBuddy(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, httpClient *http.Client) (*cliproxyauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if auth == nil {
		return nil, fmt.Errorf("codebuddy executor: auth is nil")
	}
	refreshToken := grantString(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}
	baseURL := CodeBuddyBaseURL(auth)
	client := codebuddyauth.NewClientWithBaseURL(cfg, baseURL)
	if httpClient != nil {
		client.SetHTTPClient(httpClient)
	}
	token, err := client.RefreshToken(ctx, refreshToken)
	if err != nil {
		return nil, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = token.AccessToken
	if token.RefreshToken != "" {
		auth.Metadata["refresh_token"] = token.RefreshToken
	}
	if token.ExpiresIn > 0 {
		auth.Metadata["expires_in"] = token.ExpiresIn
	}
	if interval := codebuddyauth.RefreshInterval(token); interval > 0 {
		auth.Metadata["refresh_interval_seconds"] = int(interval / time.Second)
	}
	if expiredAt := codebuddyauth.TokenExpiry(token, time.Now()); !expiredAt.IsZero() {
		expired := codebuddyauth.FormatExpires(expiredAt)
		auth.Metadata["expired"] = expired
	}
	if _, ok := auth.Metadata["base_url"]; !ok {
		auth.Metadata["base_url"] = baseURL
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	if auth.Attributes["base_url"] == "" {
		auth.Attributes["base_url"] = baseURL
	}
	if storage, ok := auth.Storage.(*codebuddyauth.TokenStorage); ok && storage != nil {
		newStorage := *storage
		newStorage.AccessToken = token.AccessToken
		if token.RefreshToken != "" {
			newStorage.RefreshToken = token.RefreshToken
		}
		if expiredAt := codebuddyauth.TokenExpiry(token, time.Now()); !expiredAt.IsZero() {
			newStorage.Expired = codebuddyauth.FormatExpires(expiredAt)
		}
		if newStorage.BaseURL == "" {
			newStorage.BaseURL = baseURL
		}
		auth.Storage = &newStorage
	}
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	auth.LastRefreshedAt = time.Now()
	return auth, nil
}

// CodeBuddyBaseURL resolves credential routing before falling back to the official endpoint.
func CodeBuddyBaseURL(auth *cliproxyauth.Auth) string {
	if auth != nil {
		if baseURL := strings.TrimSpace(auth.Attributes["base_url"]); baseURL != "" {
			return strings.TrimRight(baseURL, "/")
		}
		if baseURL := grantString(auth.Metadata, "base_url"); baseURL != "" {
			return strings.TrimRight(baseURL, "/")
		}
	}
	return codebuddyauth.DefaultBaseURL
}
