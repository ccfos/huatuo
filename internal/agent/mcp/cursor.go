// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mcp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type pagePosition struct {
	QueryIndex int `json:"query_index"`
	Offset     int `json:"offset"`
}

type cursorPayload struct {
	Tool     string       `json:"tool"`
	Digest   string       `json:"digest"`
	Position pagePosition `json:"position"`
	Expires  int64        `json:"expires"`
}

// PageCursorCodec signs query-bound positions using a process-local key.
// Restarting or changing storage configuration invalidates existing cursors.
type PageCursorCodec struct {
	key      [32]byte
	snapshot [32]byte
}

func NewPageCursorCodec(storage StorageConfig) (*PageCursorCodec, error) {
	codec := &PageCursorCodec{}
	if _, err := rand.Read(codec.key[:]); err != nil {
		return nil, fmt.Errorf("generate cursor signing key: %w", err)
	}
	data, err := json.Marshal(storage)
	if err != nil {
		return nil, err
	}
	codec.snapshot = sha256.Sum256(data)
	return codec, nil
}

func (c *PageCursorCodec) digest(request any) (string, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	hash.Write(c.snapshot[:])
	hash.Write(data)
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil)), nil
}

func (c *PageCursorCodec) Encode(tool string, request any, position pagePosition) (string, error) {
	digest, err := c.digest(request)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(cursorPayload{
		Tool:     tool,
		Digest:   digest,
		Position: position,
		Expires:  time.Now().Add(15 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (c *PageCursorCodec) Decode(cursor, tool string, request any) (pagePosition, error) {
	if cursor == "" {
		return pagePosition{}, nil
	}
	if len(cursor) > 4096 {
		return pagePosition{}, invalid("page cursor is too long")
	}
	parts := strings.Split(cursor, ".")
	if len(parts) != 2 {
		return pagePosition{}, invalid("invalid page cursor")
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return pagePosition{}, invalid("invalid page cursor encoding")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return pagePosition{}, invalid("invalid page cursor signature")
	}
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write(data)
	if !hmac.Equal(mac.Sum(nil), signature) {
		return pagePosition{}, invalid("page cursor signature is invalid or configuration changed")
	}
	var payload cursorPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return pagePosition{}, invalid("invalid page cursor payload")
	}
	digest, err := c.digest(request)
	if err != nil {
		return pagePosition{}, err
	}
	if payload.Tool != tool || payload.Digest != digest || payload.Expires <= time.Now().Unix() || payload.Position.QueryIndex < 0 || payload.Position.Offset < 0 {
		return pagePosition{}, invalid("page cursor expired or does not match this query")
	}
	return payload.Position, nil
}
