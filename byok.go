package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A provider credential is only carried by the current request or execution.
// The tag is scoped to one random task, so it cannot link a user's tasks.
func (c config) keyTag(id, key string) string {
	mac := hmac.New(sha256.New, []byte(c.APIKey))
	mac.Write([]byte(id))
	mac.Write([]byte{0})
	mac.Write([]byte(key))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c config) ownsTask(v taskStatus, key string) bool {
	if v.KeyTag == "" {
		return key == ""
	}
	return c.byok != nil && key != "" && hmac.Equal([]byte(v.KeyTag), []byte(c.keyTag(v.RequestID, key)))
}

func newUserTaskID() string {
	var nonce [16]byte
	rand.Read(nonce[:])
	return "byok-" + hex.EncodeToString(nonce[:])
}

func modelEnvironment(key string) map[string]string {
	if key == "" {
		return nil
	}
	return map[string]string{"OPENAI_API_KEY": key}
}

func providerURL() string {
	return strings.TrimRight(firstEnvDefault("OPENAI_BASE_URL", "https://api.huabot.com/v1"), "/")
}

func validateBYOK(c config) error {
	if c.Mode != "http" || c.Debug || len(c.APIKey) < 32 {
		return errors.New("SKILL2API_BYOK requires standalone HTTP, debug off and a private SKILL2API_HTTP_API_KEY of at least 32 characters")
	}
	u, err := url.Parse(providerURL())
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!(u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return errors.New("invalid BYOK provider: OPENAI_BASE_URL must use HTTPS or loopback HTTP")
	}
	return nil
}

// Check the provider before admitting new work. Existing task access and
// deletion remain available during provider outages or after key revocation.
func checkProviderKey(ctx context.Context, key string) int {
	req, err := http.NewRequestWithContext(ctx, "GET", providerURL()+"/models", nil)
	if err != nil {
		return http.StatusBadGateway
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return http.StatusBadGateway
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 401, 403, 429:
		return res.StatusCode
	case 200:
		var list struct {
			Data []json.RawMessage `json:"data"`
		}
		if json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&list) == nil && list.Data != nil {
			return 0
		}
	}
	return http.StatusBadGateway
}

// The public key is distributed separately. Only the worker has access to
// the private key, including when HTTPS terminates on a different process.
type userKeyAuth struct {
	private   *rsa.PrivateKey
	mu        sync.Mutex
	seen      map[[32]byte]int64
	nextSweep int64
}

func loadUserKeyAuth(path string) (*userKeyAuth, error) {
	invalid := errors.New("SKILL2API_BYOK_PRIVATE_KEY_FILE must contain a private RSA PEM key (3072 bits or more, permissions 0600)")
	file, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10))
	if err != nil {
		return nil, invalid
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, invalid
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		var v any
		v, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = v.(*rsa.PrivateKey)
	}
	if err != nil || key == nil || key.N.BitLen() < 3072 {
		return nil, invalid
	}
	return &userKeyAuth{private: key, seen: make(map[[32]byte]int64)}, nil
}

// Bind the randomized RSA-OAEP ciphertext to the request target. Reject
// duplicate ciphertexts even within the clock-skew window.
func (a *userKeyAuth) open(r *http.Request) string {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Skill2API-Key ")
	if !ok || len(value) > 4096 {
		return ""
	}
	stamp, encoded, ok := strings.Cut(value, ".")
	now := time.Now().Unix()
	ts, err := strconv.ParseInt(stamp, 10, 64)
	if !ok || err != nil || ts < now-60 || ts > now+60 {
		return ""
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(sealed) != a.private.Size() {
		return ""
	}
	label := []byte("skill2api-v1\n" + stamp + "\n" + r.Method + "\n" + r.URL.RequestURI())
	plain, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, a.private, sealed, label)
	if err != nil || len(plain) == 0 {
		return ""
	}
	defer clear(plain)
	for _, b := range plain {
		if b < 33 || b > 126 {
			return ""
		}
	}
	digest := sha256.Sum256(sealed)
	a.mu.Lock()
	defer a.mu.Unlock()
	if now >= a.nextSweep {
		for id, expires := range a.seen {
			if expires < now {
				delete(a.seen, id)
			}
		}
		a.nextSweep = now + 60
	}
	if _, exists := a.seen[digest]; exists {
		return ""
	}
	a.seen[digest] = ts + 60
	return string(plain)
}
