// Package acdauth resolves static bearer tokens to Core principals. Tokens are
// never logged and are only kept in memory as SHA-256 digests.
package acdauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

type actorFile struct {
	Actors []struct {
		ID          string   `json:"id"`
		Tokens      []string `json:"tokens,omitempty"`
		TokenSHA256 []string `json:"token_sha256,omitempty"`
		CreateSpace bool     `json:"create_space"`
	} `json:"actors"`
}

type Authenticator struct {
	byHash map[string]core.Principal
}

func Load(path string) (*Authenticator, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file actorFile
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("parse actors file: %w", err)
	}
	if len(file.Actors) == 0 {
		return nil, errors.New("actors file must contain at least one actor")
	}
	out := &Authenticator{byHash: map[string]core.Principal{}}
	ids := map[string]bool{}
	for _, actor := range file.Actors {
		if !core.ValidActorID(actor.ID) {
			return nil, fmt.Errorf("invalid actor id")
		}
		if ids[actor.ID] {
			return nil, fmt.Errorf("duplicate actor id %q", actor.ID)
		}
		ids[actor.ID] = true
		if len(actor.Tokens)+len(actor.TokenSHA256) == 0 {
			return nil, fmt.Errorf("actor %q has no token", actor.ID)
		}
		for _, token := range actor.Tokens {
			if len(token) < 16 || strings.ContainsAny(token, " \t\r\n,") {
				return nil, fmt.Errorf("actor %q has an invalid token", actor.ID)
			}
			if err := out.add(token, actor.ID, actor.CreateSpace); err != nil {
				return nil, err
			}
		}
		for _, digest := range actor.TokenSHA256 {
			digest = strings.ToLower(strings.TrimSpace(digest))
			if len(digest) != 64 {
				return nil, fmt.Errorf("actor %q has an invalid token_sha256", actor.ID)
			}
			if _, err := hex.DecodeString(digest); err != nil {
				return nil, fmt.Errorf("actor %q has an invalid token_sha256", actor.ID)
			}
			if err := out.addDigest(digest, actor.ID, actor.CreateSpace); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func (a *Authenticator) add(token, actor string, createSpace bool) error {
	sum := sha256.Sum256([]byte(token))
	return a.addDigest(hex.EncodeToString(sum[:]), actor, createSpace)
}

func (a *Authenticator) addDigest(digest, actor string, createSpace bool) error {
	if _, exists := a.byHash[digest]; exists {
		return errors.New("duplicate bearer token")
	}
	a.byHash[digest] = core.Principal{ID: actor, CreateSpace: createSpace}
	return nil
}

func (a *Authenticator) Authenticate(token string) (core.Principal, bool) {
	if token == "" || len(token) > 512 {
		return core.Principal{}, false
	}
	sum := sha256.Sum256([]byte(token))
	p, ok := a.byHash[hex.EncodeToString(sum[:])]
	return p, ok
}

// Bearer extracts exactly one well-formed bearer token.
func Bearer(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" ||
		strings.ContainsAny(token, " \t,") {
		return "", false
	}
	return token, true
}
