package src

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// SecurityManager handles authentication, authorization, and encryption
type SecurityManager struct {
	apiKeys  map[string]*APIKey
	sessions map[string]*Session
	aead     cipher.AEAD
	mu       sync.RWMutex
	config   *SecurityConfig
}

// APIKey represents an API key with permissions
type APIKey struct {
	Key         string
	Name        string
	Permissions []string
	CreatedAt   time.Time
	LastUsed    time.Time
	Enabled     bool
}

// Session represents a user session
type Session struct {
	ID        string
	UserID    string
	CreatedAt time.Time
	ExpiresAt time.Time
	IPAddress string
}

// NewSecurityManager creates a new security manager
func NewSecurityManager(config *SecurityConfig) (*SecurityManager, error) {
	if !config.Enabled {
		return nil, nil
	}

	var aead cipher.AEAD
	if config.EnableEncryption {
		var err error
		aead, err = newAEAD(config.EncryptionKey)
		if err != nil {
			return nil, err
		}
	}

	sm := &SecurityManager{
		apiKeys:  make(map[string]*APIKey),
		sessions: make(map[string]*Session),
		aead:     aead,
		config:   config,
	}

	// Initialize with configured API keys
	for _, token := range config.AuthTokens {
		sm.CreateAPIKey(token, "default", []string{"read", "write"})
	}

	return sm, nil
}

// CreateAPIKey creates a new API key
func (sm *SecurityManager) CreateAPIKey(key, name string, permissions []string) {
	if sm == nil {
		return
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	sm.apiKeys[key] = &APIKey{
		Key:         key,
		Name:        name,
		Permissions: append([]string(nil), permissions...),
		CreatedAt:   time.Now(),
		Enabled:     true,
	}
}

// ValidateAPIKey validates an API key and returns permissions
func (sm *SecurityManager) ValidateAPIKey(key string) ([]string, bool) {
	if sm == nil || !sm.config.RequireAuth {
		return []string{"read", "write"}, true
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	apiKey, exists := sm.apiKeys[key]
	if !exists || !apiKey.Enabled {
		return nil, false
	}

	// Update last used time
	apiKey.LastUsed = time.Now()
	return append([]string(nil), apiKey.Permissions...), true
}

// CreateSession creates a new session
func (sm *SecurityManager) CreateSession(userID, ipAddress string) string {
	if sm == nil {
		return ""
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	sessionID := generateRandomString(32)
	sm.sessions[sessionID] = &Session{
		ID:        sessionID,
		UserID:    userID,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(24 * time.Hour),
		IPAddress: ipAddress,
	}

	return sessionID
}

// ValidateSession validates a session
func (sm *SecurityManager) ValidateSession(sessionID, ipAddress string) (string, bool) {
	if sm == nil {
		return "", false
	}

	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, exists := sm.sessions[sessionID]
	if !exists || time.Now().After(session.ExpiresAt) {
		return "", false
	}

	// Optional IP validation
	if session.IPAddress != ipAddress {
		return "", false
	}

	return session.UserID, true
}

func newAEAD(encoded string) (cipher.AEAD, error) {
	key, err := hex.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("encryption requires a 32-byte key encoded as 64 hex digits")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Encrypt uses a fresh random nonce, included in the result by crypto/cipher.
func (sm *SecurityManager) Encrypt(data []byte) ([]byte, error) {
	if sm == nil || sm.aead == nil {
		return data, nil
	}
	return sm.aead.Seal(nil, nil, data, []byte("dcache-data-v1")), nil
}

func (sm *SecurityManager) Decrypt(data []byte) ([]byte, error) {
	if sm == nil || sm.aead == nil {
		return data, nil
	}
	return sm.aead.Open(nil, nil, data, []byte("dcache-data-v1"))
}

// AuthMiddleware provides HTTP authentication middleware
func (sm *SecurityManager) AuthMiddleware(next http.HandlerFunc, requiredPermissions []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sm == nil || !sm.config.RequireAuth {
			next(w, r)
			return
		}

		// Check API key in header
		apiKey := r.Header.Get("X-API-Key")
		if apiKey == "" {
			// Check Authorization header
			auth := r.Header.Get("Authorization")
			if strings.HasPrefix(auth, "Bearer ") {
				apiKey = strings.TrimPrefix(auth, "Bearer ")
			}
		}

		if apiKey == "" {
			http.Error(w, "API key required", http.StatusUnauthorized)
			return
		}

		permissions, valid := sm.ValidateAPIKey(apiKey)
		if !valid {
			http.Error(w, "Invalid API key", http.StatusUnauthorized)
			return
		}

		// Check permissions
		if !sm.hasPermission(permissions, requiredPermissions) {
			http.Error(w, "Insufficient permissions", http.StatusForbidden)
			return
		}

		next(w, r)
	}
}

// CORSMiddleware handles CORS
func (sm *SecurityManager) CORSMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sm == nil {
			next(w, r)
			return
		}

		origin := r.Header.Get("Origin")
		if sm.isAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
		w.Header().Set("Access-Control-Max-Age", "3600")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next(w, r)
	}
}

// Helper functions

func (sm *SecurityManager) hasPermission(userPermissions, requiredPermissions []string) bool {
	if len(requiredPermissions) == 0 {
		return true
	}

	permissionSet := make(map[string]bool)
	for _, perm := range userPermissions {
		permissionSet[perm] = true
	}

	for _, required := range requiredPermissions {
		if !permissionSet[required] {
			return false
		}
	}

	return true
}

func (sm *SecurityManager) isAllowedOrigin(origin string) bool {
	if len(sm.config.AllowedOrigins) == 0 {
		return false
	}

	for _, allowed := range sm.config.AllowedOrigins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}

	return false
}

func generateRandomString(length int) string {
	bytes := make([]byte, length)
	rand.Read(bytes)
	return base64.URLEncoding.EncodeToString(bytes)[:length]
}

// HashPassword produces a versioned password verifier. Legacy unsalted
// hashes must be reset before use. This is separate from bearer-token auth.
func HashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	return passwordVerifier(password, salt)
}

func passwordVerifier(password string, salt []byte) string {
	key, err := pbkdf2.Key(sha256.New, password, salt, 600000, 32)
	if err != nil {
		panic(err)
	} // fixed, valid output length
	return "pbkdf2-sha256$600000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(key)
}

func ComparePassword(password, hash string) bool {
	fields := strings.SplitN(hash, "$", 4)
	if len(fields) != 4 || len(fields[2]) != 32 || len(fields[3]) != 64 {
		return false
	}
	salt, err := hex.DecodeString(fields[2])
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(passwordVerifier(password, salt)), []byte(hash)) == 1
}
