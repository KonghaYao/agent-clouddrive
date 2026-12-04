// Package template validates fixed project directories and file paths.
package template

import (
	"errors"
	"github.com/agentclouddrive/agent-clouddrive/internal/domain"
	"path"
	"slices"
	"strings"
)

var ErrInvalid = errors.New("invalid template path")

// Use the drive's Unicode and reserved-name rules. Reject ambiguous separators
// and bound indexed path keys so callers get validation errors before SQL.
func Path(raw string) (string, error) {
	p, err := domain.NormalizePath(raw)
	if err != nil || len(p) > 1800 || strings.Contains(raw, "//") || (raw != "/" && strings.HasSuffix(raw, "/")) {
		return "", ErrInvalid
	}
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if strings.TrimSpace(part) != part {
			return "", ErrInvalid
		}
	}
	return p, nil
}

func Folders(paths []string) ([]string, error) {
	if len(paths) == 0 || len(paths) > 1024 {
		return nil, ErrInvalid
	}
	set := map[string]bool{}
	for _, raw := range paths {
		p, err := Path(raw)
		if err != nil {
			return nil, err
		}
		for {
			if set[p] {
				break
			}
			set[p] = true
			if len(set) > 1024 {
				return nil, ErrInvalid
			}
			if path.Dir(p) == "/" {
				break
			}
			p = path.Dir(p)
		}
	}
	result := make([]string, 0, len(set))
	for p := range set {
		result = append(result, p)
	}
	slices.Sort(result)
	return result, nil
}

// Allows checks a canonical file path against the normalized template.
func Allows(folders []string, p string) bool {
	return p != "/" && slices.Contains(folders, path.Dir(p)) && !slices.Contains(folders, p)
}
