package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// OAuthConfig 配置远程 MCP 服务器的 OAuth 2.1 + PKCE + RFC 9728 认证。
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
	// TokenURL / AuthURL 可选；为空时通过 RFC 9728 /.well-known/oauth-protected-resource
	// 与 /.well-known/oauth-authorization-server 自动发现。
	TokenURL string
	AuthURL  string
	// TokenStore 可选持久化令牌存储；默认内存存储。
	TokenStore OAuthTokenStore
	// InitialToken 可选预置访问令牌 / 刷新令牌（自动触发过期刷新）。
	InitialToken *oauth2.Token
	HTTPClient   *http.Client
}

// OAuthTokenStore 定义 OAuth 令牌的持久化接口。
type OAuthTokenStore interface {
	Load(serverURL string) (*oauth2.Token, error)
	Save(serverURL string, tok *oauth2.Token) error
}

// MemoryTokenStore 是默认的进程内令牌存储。
type MemoryTokenStore struct {
	mu     sync.RWMutex
	tokens map[string]*oauth2.Token
}

// NewMemoryTokenStore 创建内存令牌存储。
func NewMemoryTokenStore() *MemoryTokenStore {
	return &MemoryTokenStore{tokens: make(map[string]*oauth2.Token)}
}

func (s *MemoryTokenStore) Load(serverURL string) (*oauth2.Token, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tok := s.tokens[serverURL]
	if tok == nil {
		return nil, nil
	}
	cp := *tok
	return &cp, nil
}

func (s *MemoryTokenStore) Save(serverURL string, tok *oauth2.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = make(map[string]*oauth2.Token)
	}
	if tok == nil {
		delete(s.tokens, serverURL)
		return nil
	}
	cp := *tok
	s.tokens[serverURL] = &cp
	return nil
}

// ProtectedResourceMetadata 是 RFC 9728 受保护资源元数据。
type ProtectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported,omitempty"`
}

// AuthServerMetadata 是 RFC 8414 授权服务器元数据。
type AuthServerMetadata struct {
	Issuer                        string   `json:"issuer"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	RegistrationEndpoint          string   `json:"registration_endpoint,omitempty"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported,omitempty"`
}

// PKCEChallenge 保存一次 OAuth 2.1 S256 PKCE 交换所需的 verifier 与 challenge。
type PKCEChallenge struct {
	Verifier  string
	Challenge string
	Method    string // "S256"
}

// GeneratePKCE 生成符合 RFC 7636 的 S256 PKCE 参数对。
func GeneratePKCE() (PKCEChallenge, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return PKCEChallenge{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return PKCEChallenge{
		Verifier:  verifier,
		Challenge: challenge,
		Method:    "S256",
	}, nil
}

// DiscoverOAuth 按 RFC 9728 -> RFC 8414 自动发现远程 MCP 服务器的授权与令牌端点。
func DiscoverOAuth(ctx context.Context, serverURL string, httpClient *http.Client) (*ProtectedResourceMetadata, *AuthServerMetadata, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, nil, fmt.Errorf("mcp/oauth: 无效服务器地址 %q", serverURL)
	}
	origin := u.Scheme + "://" + u.Host
	prmURL := origin + "/.well-known/oauth-protected-resource"

	var prm ProtectedResourceMetadata
	if err := fetchJSON(ctx, httpClient, prmURL, &prm); err != nil {
		return nil, nil, fmt.Errorf("mcp/oauth: 获取受保护资源元数据失败: %w", err)
	}
	if len(prm.AuthorizationServers) == 0 {
		return &prm, nil, fmt.Errorf("mcp/oauth: 资源元数据未声明 authorization_servers")
	}
	authServer := strings.TrimRight(prm.AuthorizationServers[0], "/")
	var asm AuthServerMetadata
	if err := fetchJSON(ctx, httpClient, authServer+"/.well-known/oauth-authorization-server", &asm); err != nil {
		return &prm, nil, fmt.Errorf("mcp/oauth: 获取授权服务器元数据失败: %w", err)
	}
	return &prm, &asm, nil
}

func fetchJSON(ctx context.Context, client *http.Client, targetURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// oauthTransport 自动为 MCP HTTP 请求附带 Bearer 令牌并在过期时经 RefreshToken 刷新。
type oauthTransport struct {
	serverURL string
	cfg       *OAuthConfig
	store     OAuthTokenStore
	base      http.RoundTripper
	mu        sync.Mutex
	o2cfg     *oauth2.Config
}

func newOAuthTransport(serverURL string, cfg *OAuthConfig, base http.RoundTripper) *oauthTransport {
	store := cfg.TokenStore
	if store == nil {
		store = NewMemoryTokenStore()
	}
	if cfg.InitialToken != nil {
		_ = store.Save(serverURL, cfg.InitialToken)
	}
	if base == nil {
		base = http.DefaultTransport
	}
	t := &oauthTransport{
		serverURL: serverURL,
		cfg:       cfg,
		store:     store,
		base:      base,
	}
	if cfg.TokenURL != "" {
		t.o2cfg = &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Scopes:       cfg.Scopes,
			Endpoint: oauth2.Endpoint{
				AuthURL:  cfg.AuthURL,
				TokenURL: cfg.TokenURL,
			},
		}
	}
	return t
}

func (t *oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.ensureToken(req.Context())
	if err == nil && tok != nil && tok.AccessToken != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	}
	return t.base.RoundTrip(req)
}

func (t *oauthTransport) ensureToken(ctx context.Context) (*oauth2.Token, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	tok, err := t.store.Load(t.serverURL)
	if err != nil || tok == nil {
		return tok, err
	}
	if tok.Valid() || tok.RefreshToken == "" {
		return tok, nil
	}
	if t.o2cfg == nil {
		_, asm, derr := DiscoverOAuth(ctx, t.serverURL, t.cfg.HTTPClient)
		if derr != nil || asm == nil || asm.TokenEndpoint == "" {
			return tok, derr
		}
		t.o2cfg = &oauth2.Config{
			ClientID:     t.cfg.ClientID,
			ClientSecret: t.cfg.ClientSecret,
			RedirectURL:  t.cfg.RedirectURL,
			Scopes:       t.cfg.Scopes,
			Endpoint: oauth2.Endpoint{
				AuthURL:  asm.AuthorizationEndpoint,
				TokenURL: asm.TokenEndpoint,
			},
		}
	}
	if t.cfg.HTTPClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, t.cfg.HTTPClient)
	}
	fresh, err := t.o2cfg.TokenSource(ctx, tok).Token()
	if err != nil {
		return tok, err
	}
	_ = t.store.Save(t.serverURL, fresh)
	return fresh, nil
}
