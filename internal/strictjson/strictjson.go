// Copyright 2023 Paolo Fabio Zaino
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package strictjson decodes security-sensitive JSON documents while rejecting
// duplicate object keys, unknown struct fields, excessive nesting and trailing
// documents. Key duplication is case-insensitive because encoding/json matches
// struct fields case-insensitively.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const maxDepth = 64

var (
	// ErrDuplicateKey reports a repeated key in one JSON object.
	ErrDuplicateKey = errors.New("duplicate object key")
	// ErrDepth reports a document nested beyond the supported depth.
	ErrDepth = errors.New("maximum JSON depth exceeded")
)

// Decode validates data and decodes exactly one JSON value into target. The
// validation pass is separate from decoding so duplicate keys are rejected at
// every nesting level, not only where encoding/json happens to preserve them.
func Decode(data []byte, target any) error {
	if target == nil {
		return fmt.Errorf("strictjson: nil target")
	}
	validator := json.NewDecoder(bytes.NewReader(data))
	if err := validateValue(validator, 1, "$"); err != nil {
		return err
	}
	if token, err := validator.Token(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("strictjson: more than one JSON value (next token %v)", token)
		}
		return fmt.Errorf("strictjson: trailing data: %w", err)
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("strictjson: more than one JSON value (next token %v)", token)
		}
		return fmt.Errorf("strictjson: trailing data: %w", err)
	}
	return nil
}

func validateValue(decoder *json.Decoder, depth int, path string) error {
	if depth > maxDepth {
		return fmt.Errorf("%w at %s", ErrDepth, path)
	}
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("strictjson: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}

	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return fmt.Errorf("strictjson: %w", err)
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("strictjson: object key is not a string")
			}
			normalized := strings.ToLower(key)
			if _, exists := seen[normalized]; exists {
				return fmt.Errorf("%w at %s.%s", ErrDuplicateKey, path, key)
			}
			seen[normalized] = struct{}{}
			if err := validateValue(decoder, depth+1, path+"."+key); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("strictjson: %w", err)
		}
		if end != json.Delim('}') {
			return fmt.Errorf("strictjson: object is not terminated")
		}
	case '[':
		index := 0
		for decoder.More() {
			if err := validateValue(decoder, depth+1, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
			index++
		}
		end, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("strictjson: %w", err)
		}
		if end != json.Delim(']') {
			return fmt.Errorf("strictjson: array is not terminated")
		}
	default:
		return fmt.Errorf("strictjson: unexpected delimiter %q", delim)
	}
	return nil
}
