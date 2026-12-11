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

package main

import (
	"context"
	"log/slog"
	"testing"

	"github.com/pzaino/RBee/internal/config"
)

func TestNewLoggerLevelsAndFormats(t *testing.T) {
	for _, format := range []string{"json", "text"} {
		for _, tc := range []struct {
			level string
			want  slog.Level
		}{
			{level: "debug", want: slog.LevelDebug},
			{level: "info", want: slog.LevelInfo},
			{level: "warn", want: slog.LevelWarn},
			{level: "error", want: slog.LevelError},
		} {
			logger, err := newLogger(config.LoggingConfig{Level: tc.level, Format: format})
			if err != nil {
				t.Fatalf("newLogger(%s,%s): %v", format, tc.level, err)
			}
			if !logger.Enabled(context.Background(), tc.want) {
				t.Fatalf("%s logger does not enable %s", format, tc.level)
			}
		}
	}
}

func TestNewLoggerRejectsInvalidSettings(t *testing.T) {
	if _, err := newLogger(config.LoggingConfig{Level: "verbose", Format: "json"}); err == nil {
		t.Fatal("newLogger accepted an invalid level")
	}
	if _, err := newLogger(config.LoggingConfig{Level: "info", Format: "xml"}); err == nil {
		t.Fatal("newLogger accepted an invalid format")
	}
}
