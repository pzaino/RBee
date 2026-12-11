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

package strictjson

import (
	"errors"
	"strings"
	"testing"
)

type testDocument struct {
	Name string `json:"name"`
	Sub  struct {
		Value int `json:"value"`
	} `json:"sub"`
}

func TestDecodeAcceptsOneObject(t *testing.T) {
	var document testDocument
	if err := Decode([]byte(`{"name":"ok","sub":{"value":1}}`), &document); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if document.Name != "ok" || document.Sub.Value != 1 {
		t.Fatalf("document = %#v", document)
	}
}

func TestDecodeRejectsDuplicateKeys(t *testing.T) {
	tests := []string{
		`{"name":"a","name":"b"}`,
		`{"sub":{"value":1,"value":2}}`,
		`{"name":"a","sub":{"value":1},"sub":{"value":2}}`,
		`{"name":"a","Name":"b"}`,
	}
	for _, body := range tests {
		var document testDocument
		err := Decode([]byte(body), &document)
		if !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("Decode(%s) error = %v, want ErrDuplicateKey", body, err)
		}
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	var document testDocument
	if err := Decode([]byte(`{"name":"ok","extra":true}`), &document); err == nil {
		t.Fatal("Decode accepted an unknown field")
	}
}

func TestDecodeRejectsTrailingDocuments(t *testing.T) {
	var document testDocument
	if err := Decode([]byte(`{"name":"ok"} {"name":"again"}`), &document); err == nil {
		t.Fatal("Decode accepted a second document")
	}
}

func TestDecodeRejectsExcessiveDepth(t *testing.T) {
	body := strings.Repeat(`{"a":`, maxDepth+1) + `null` + strings.Repeat(`}`, maxDepth+1)
	var document any
	if err := Decode([]byte(body), &document); !errors.Is(err, ErrDepth) {
		t.Fatalf("Decode depth error = %v, want ErrDepth", err)
	}
}

func TestDecodeAcceptsArrayDocuments(t *testing.T) {
	var documents []testDocument
	if err := Decode([]byte(`[{"name":"a"},{"name":"b"}]`), &documents); err != nil {
		t.Fatalf("Decode array: %v", err)
	}
	if len(documents) != 2 || documents[0].Name != "a" || documents[1].Name != "b" {
		t.Fatalf("documents = %#v", documents)
	}
}

func TestDecodeRejectsMalformedDocuments(t *testing.T) {
	for _, body := range []string{
		`{"name":}`,
		`{"name":"a"`,
		`[{"name":"a"}`,
		`nonsense`,
	} {
		var document testDocument
		if err := Decode([]byte(body), &document); err == nil {
			t.Fatalf("Decode(%s) succeeded", body)
		}
	}
}

func TestDecodeRejectsNilTarget(t *testing.T) {
	if err := Decode([]byte(`{}`), nil); err == nil {
		t.Fatal("Decode accepted a nil target")
	}
}
