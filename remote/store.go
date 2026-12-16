package remote

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

const redisKey = "claude2api:dashboard:v1"

var ErrConflict = errors.New("dashboard changed, reload and retry")
var unavailable = errors.New("redis unavailable")

type Store struct {
	url, token string
	cipher.AEAD
}

func NewStore() (*Store, error) {
	url := strings.TrimSpace(os.Getenv("UPSTASH_REDIS_REST_URL"))
	token := strings.TrimSpace(os.Getenv("UPSTASH_REDIS_REST_TOKEN"))
	key, err := hex.DecodeString(strings.TrimSpace(os.Getenv("DASHBOARD_ENCRYPTION_KEY")))
	if err != nil || len(key) != 32 || !strings.HasPrefix(url, "https://") || token == "" {
		return nil, unavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Store{url, token, a}, nil
}

func (s *Store) command(ctx context.Context, args ...string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	body, _ := json.Marshal(args)
	req, err := http.NewRequestWithContext(ctx, "POST", s.url, bytes.NewReader(body))
	if err != nil {
		return nil, unavailable
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, unavailable
	}
	defer res.Body.Close()
	var reply struct {
		Result json.RawMessage
		Error  string
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&reply) != nil || reply.Error != "" || reply.Result == nil {
		return nil, unavailable
	}
	return reply.Result, nil
}
func (s *Store) Load(ctx context.Context) (string, []byte, error) {
	result, err := s.command(ctx, "GET", redisKey)
	if err != nil || string(result) == "null" {
		return "", nil, err
	}
	var version string
	if json.Unmarshal(result, &version) != nil {
		return "", nil, unavailable
	}
	raw, err := base64.StdEncoding.DecodeString(version)
	if err != nil {
		return "", nil, err
	}
	data, err := s.Open(nil, nil, raw, []byte(redisKey))
	return version, data, err
}

// Compare and set prevents two instances overwriting concurrent dashboard edits.
func (s *Store) Save(ctx context.Context, version string, data []byte) error {
	const script = "if (redis.call('GET',KEYS[1]) or '') ~= ARGV[1] then return 0 end redis.call('SET',KEYS[1],ARGV[2]) return 1"
	value := base64.StdEncoding.EncodeToString(s.Seal(nil, nil, data, []byte(redisKey)))
	result, err := s.command(ctx, "EVAL", script, "1", redisKey, version, value)
	if err != nil {
		return err
	}
	if string(result) != "1" {
		return ErrConflict
	}
	return nil
}
