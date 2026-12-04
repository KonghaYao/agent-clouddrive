package core

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
)

type pageCursor struct {
	Version int    `json:"v"`
	Kind    string `json:"k"`
	Space   string `json:"s"`
	Parent  string `json:"p,omitempty"`
	File    string `json:"f,omitempty"`
	Query   string `json:"q,omitempty"`
	Rank    int    `json:"r,omitempty"`
	Name    string `json:"n,omitempty"`
	ID      string `json:"i,omitempty"`
	Seq     int64  `json:"q2,omitempty"`
	Path    string `json:"pt,omitempty"`
}

func encodeCursor(c pageCursor) string {
	c.Version = 1
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(raw, kind, space string) (*pageCursor, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) > 2048 {
		return nil, invalidf("invalid cursor")
	}
	var c pageCursor
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, invalidf("invalid cursor")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, invalidf("invalid cursor")
	}
	if c.Version != 1 || c.Kind != kind || c.Space != space {
		return nil, invalidf("cursor does not belong to this collection")
	}
	return &c, nil
}

func pageLimit(requested int) (int, error) {
	if requested == 0 {
		return 50, nil
	}
	if requested < 1 || requested > 200 {
		return 0, invalidf("limit must be between 1 and 200")
	}
	return requested, nil
}
