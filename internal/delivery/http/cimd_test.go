// mcp-memory-server-go - Personal Knowledge Graph MCP Server
// Copyright (C) 2026  Faiq Najib
//
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOpenIDConfigurationDiscovery(t *testing.T) {
	cfg := testConfig()
	oauth := NewOAuthService(cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", oauth.HandleMetadata)

	req := httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var meta map[string]any
	if err := json.NewDecoder(w.Body).Decode(&meta); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if meta["issuer"] != cfg.PublicURL {
		t.Errorf("issuer = %v, want %s", meta["issuer"], cfg.PublicURL)
	}
	if meta["authorization_endpoint"] != cfg.PublicURL+"/oauth/authorize" {
		t.Errorf("authorization_endpoint = %v", meta["authorization_endpoint"])
	}
	if meta["token_endpoint"] != cfg.PublicURL+"/oauth/token" {
		t.Errorf("token_endpoint = %v", meta["token_endpoint"])
	}
	if meta["client_id_metadata_document_supported"] != true {
		t.Errorf("client_id_metadata_document_supported = %v, want true", meta["client_id_metadata_document_supported"])
	}
}

func TestCIMDOAuthFlow(t *testing.T) {
	cfg := testConfig()
	oauth := NewOAuthService(cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/authorize", oauth.HandleAuthorize)
	mux.HandleFunc("/oauth/token", oauth.HandleToken)

	// Mock CIMD server serving client metadata document
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  "https://gemini.google.com/oauth/client.json",
			"client_name":                "Google Gemini",
			"redirect_uris":              []string{"https://oauth-redirect.googleusercontent.com/r/gemini"},
			"token_endpoint_auth_method": "none",
		})
	}))
	defer ts.Close()

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	t.Run("authorize with CIMD url fetches metadata and issues code", func(t *testing.T) {
		redirectURI := "https://oauth-redirect.googleusercontent.com/r/gemini"
		authURL := "/oauth/authorize?client_id=" + url.QueryEscape(ts.URL) +
			"&redirect_uri=" + url.QueryEscape(redirectURI) +
			"&response_type=code" +
			"&state=state123" +
			"&code_challenge=" + challenge +
			"&code_challenge_method=S256"

		req := httptest.NewRequest(http.MethodGet, authURL, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302. body: %s", w.Code, w.Body.String())
		}
		loc := w.Header().Get("Location")
		if !strings.HasPrefix(loc, redirectURI+"?code=") {
			t.Fatalf("location = %q, want redirect to %s", loc, redirectURI)
		}
		if !strings.Contains(loc, "&state=state123") {
			t.Errorf("location missing state: %q", loc)
		}

		u, _ := url.Parse(loc)
		code := u.Query().Get("code")
		if code == "" {
			t.Fatal("empty code in callback")
		}

		// Exchange code for token via PKCE (public client, no secret)
		tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(
			"grant_type=authorization_code&client_id="+url.QueryEscape(ts.URL)+
				"&code="+url.QueryEscape(code)+
				"&redirect_uri="+url.QueryEscape(redirectURI)+
				"&code_verifier="+url.QueryEscape(verifier),
		))
		tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tokenW := httptest.NewRecorder()
		mux.ServeHTTP(tokenW, tokenReq)

		if tokenW.Code != http.StatusOK {
			t.Fatalf("token status = %d, want 200. body: %s", tokenW.Code, tokenW.Body.String())
		}
		var tokenResp map[string]any
		if err := json.NewDecoder(tokenW.Body).Decode(&tokenResp); err != nil {
			t.Fatalf("decode token: %v", err)
		}
		if tokenResp["access_token"] == "" || tokenResp["access_token"] == nil {
			t.Error("access_token is empty")
		}
		if tokenResp["refresh_token"] == "" || tokenResp["refresh_token"] == nil {
			t.Error("refresh_token is empty")
		}
	})

	t.Run("fallback URL client accepts valid HTTPS redirect_uri", func(t *testing.T) {
		// When metadata fetch fails (e.g. unreachable), fallback allows valid HTTPS redirect
		clientID := "https://gemini.google.com/client"
		redirectURI := "https://oauth-redirect.googleusercontent.com/r/gemini-fallback"
		authURL := "/oauth/authorize?client_id=" + url.QueryEscape(clientID) +
			"&redirect_uri=" + url.QueryEscape(redirectURI) +
			"&response_type=code" +
			"&state=xyz"

		req := httptest.NewRequest(http.MethodGet, authURL, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302. body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("insecure redirect URI is rejected", func(t *testing.T) {
		clientID := "https://gemini.google.com/client"
		authURL := "/oauth/authorize?client_id=" + url.QueryEscape(clientID) +
			"&redirect_uri=" + url.QueryEscape("http://evil.com/callback") +
			"&response_type=code"

		req := httptest.NewRequest(http.MethodGet, authURL, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})
}

func TestRouterMCPRootAndOpenID(t *testing.T) {
	cfg := testConfig()
	cfg.APIToken = "testtoken"
	oauth := NewOAuthService(cfg)
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0"}`))
	})
	ui := &UI{Cfg: cfg, Tmpl: MustParseTemplates(), Session: NewSession(cfg)}
	router := NewRouter(cfg, mcpHandler, oauth, ui, nil)

	t.Run("GET /.well-known/openid-configuration returns 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	})

	t.Run("POST / unauthorized returns 401 challenge", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
		if challenge := w.Header().Get("WWW-Authenticate"); !strings.Contains(challenge, "resource_metadata=") {
			t.Fatalf("challenge = %q, want WWW-Authenticate header", challenge)
		}
	})

	t.Run("POST / authorized delegates to mcpHandler", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set("Authorization", "Bearer testtoken")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if !strings.Contains(w.Body.String(), "jsonrpc") {
			t.Fatalf("body = %q, want jsonrpc", w.Body.String())
		}
	})

	t.Run("GET / redirects to /ui", func(t *testing.T) {
		// With session cookie, GET / redirects to /ui
		sessCookie := sessionCookieName + "=" + ui.Session.signCookieValue(9999999999)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", sessCookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want 303", w.Code)
		}
		if loc := w.Header().Get("Location"); loc != "/ui" {
			t.Fatalf("location = %q, want /ui", loc)
		}
	})
}
