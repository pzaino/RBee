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

// Package api defines the request and response contract shared by RBee
// clients and the management server. It is independent of HTTP, the desktop
// backend and the internal authorization policy.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Action identifies one supported desktop command.
type Action string

const (
	ActionMoveMouse  Action = "moveMouse"
	ActionClick      Action = "click"
	ActionRightClick Action = "right_click"
	ActionType       Action = "type"
	ActionKeyTap     Action = "keyTap"
	ActionScroll     Action = "scroll"
)

var (
	// ErrUnknownAction is returned for an action outside the supported set.
	ErrUnknownAction = errors.New("unknown action")
	// ErrEmptyBatch is returned when a batch contains no commands.
	ErrEmptyBatch = errors.New("batch must contain at least one command")
	// ErrInvalidParameter is returned for a syntactically valid but unusable
	// command parameter.
	ErrInvalidParameter = errors.New("invalid command parameter")
	// ErrInvalidKey is returned for a key outside the supported tap set.
	ErrInvalidKey = errors.New("invalid key")
	// ErrGeometryRequired reports a v2 coordinate command without an expected
	// display generation.
	ErrGeometryRequired = errors.New("expected geometry generation required")
)

const (
	// MaxScrollMagnitudeHardLimit is the absolute total-detent ceiling shared
	// by configuration, API validation and the executor.
	MaxScrollMagnitudeHardLimit = 10000
	// ScrollUnitWheelDetent identifies the v2 scroll unit.
	ScrollUnitWheelDetent = "wheel_detent"
)

// Limits carries deployment limits applied to a command.
type Limits struct {
	// MaxTextBytes bounds the UTF-8 byte length of type text. Zero disables
	// the local check.
	MaxTextBytes int
	// PrintableASCII restricts type text to bytes 0x20 through 0x7e.
	PrintableASCII bool
	// MaxScrollMagnitude bounds abs(dx)+abs(dy) for one scroll command. Zero
	// means the absolute hard ceiling; it never disables that ceiling.
	MaxScrollMagnitude int
}

// Command is one desktop command request.
type Command struct {
	Action             Action  `json:"action"`
	Value              string  `json:"value,omitempty"`
	X                  int     `json:"x,omitempty"`
	Y                  int     `json:"y,omitempty"`
	DX                 int     `json:"dx,omitempty"`
	DY                 int     `json:"dy,omitempty"`
	ExpectedGeneration *uint64 `json:"expected_generation,omitempty"`
	ExpectedFocus      string  `json:"expected_focus,omitempty"`

	hasValue         bool
	hasX             bool
	hasY             bool
	hasDX            bool
	hasDY            bool
	hasExpectedFocus bool
}

// MarshalJSON preserves explicit zero target coordinates, which plain
// omitempty tags cannot distinguish from an omitted field.
func (c Command) MarshalJSON() ([]byte, error) {
	type wireCommand struct {
		Action             Action  `json:"action"`
		Value              string  `json:"value,omitempty"`
		X                  *int    `json:"x,omitempty"`
		Y                  *int    `json:"y,omitempty"`
		DX                 *int    `json:"dx,omitempty"`
		DY                 *int    `json:"dy,omitempty"`
		ExpectedGeneration *uint64 `json:"expected_generation,omitempty"`
		ExpectedFocus      *string `json:"expected_focus,omitempty"`
	}
	wire := wireCommand{Action: c.Action, Value: c.Value, ExpectedGeneration: c.ExpectedGeneration}
	if c.hasExpectedFocus || c.ExpectedFocus != "" {
		token := c.ExpectedFocus
		wire.ExpectedFocus = &token
	}
	if c.Action == ActionScroll {
		// Scroll deltas are explicit even when zero; unused fields stay off
		// the wire for non-scroll commands.
		if c.hasDX || c.DX != 0 {
			dx := c.DX
			wire.DX = &dx
		}
		if c.hasDY || c.DY != 0 {
			dy := c.DY
			wire.DY = &dy
		}
	} else {
		if c.hasX || c.X != 0 {
			x := c.X
			wire.X = &x
		}
		if c.hasY || c.Y != 0 {
			y := c.Y
			wire.Y = &y
		}
	}
	return json.Marshal(wire)
}

// HasScrollDeltas reports whether scroll deltas were explicitly supplied.
func (c Command) HasScrollDeltas() bool {
	return c.hasDX && c.hasDY
}

// HasExpectedFocus reports whether an expected-focus guard was supplied.
func (c Command) HasExpectedFocus() bool {
	return c.hasExpectedFocus || c.ExpectedFocus != ""
}

// SetExpectedFocus attaches an observed focus token as a pre-dispatch guard.
func (c *Command) SetExpectedFocus(token string) {
	c.ExpectedFocus = token
	c.hasExpectedFocus = true
}

// ValidateFocusToken checks the fixed 64-character lowercase hexadecimal token
// shape shared by the API, executor and SDK.
func ValidateFocusToken(token string) error {
	if len(token) != FocusTokenLength {
		return fmt.Errorf("%w: focus token must be %d lowercase hexadecimal characters", ErrInvalidParameter, FocusTokenLength)
	}
	for i := 0; i < len(token); i++ {
		ch := token[i]
		if ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' {
			continue
		}
		return fmt.Errorf("%w: focus token must be lowercase hexadecimal", ErrInvalidParameter)
	}
	return nil
}

// SetScroll marks the command as carrying explicit positive/negative deltas.
func (c *Command) SetScroll(dx, dy int) {
	c.DX = dx
	c.DY = dy
	c.hasDX = true
	c.hasDY = true
}

// HasTarget reports whether both target coordinates were explicitly supplied.
// It distinguishes a targeted click at 0,0 from a click at the current pointer.
func (c Command) HasTarget() bool {
	return c.hasX && c.hasY
}

// HasPartialTarget reports whether only one target coordinate was supplied.
func (c Command) HasPartialTarget() bool {
	return c.hasX != c.hasY
}

// SetExpectedGeneration binds a coordinate-dependent command to the geometry
// generation the caller observed.
func (c *Command) SetExpectedGeneration(generation uint64) {
	c.ExpectedGeneration = &generation
}

// RequiresGeometry reports whether the command depends on live generation.
func (c Command) RequiresGeometry() bool {
	if c.Action == ActionMoveMouse {
		return true
	}
	return (c.Action == ActionClick || c.Action == ActionRightClick) && c.HasTarget()
}

// ValidateV2 applies the v2-only geometry and parameter requirements.
func (c Command) ValidateV2() error {
	return c.ValidateV2WithLimits(Limits{})
}

// ValidateV2WithLimits applies v2-only requirements plus deployment limits.
func (c Command) ValidateV2WithLimits(limits Limits) error {
	if c.Action == ActionScroll {
		return c.validateScrollV2(limits)
	}
	if c.hasDX || c.hasDY || c.DX != 0 || c.DY != 0 {
		return fmt.Errorf("%w: scroll deltas are not supported for this action", ErrInvalidParameter)
	}
	if c.Action == ActionMoveMouse && !c.HasTarget() {
		return fmt.Errorf("%w: moveMouse requires explicit x and y", ErrInvalidParameter)
	}
	if c.HasExpectedFocus() {
		switch c.Action {
		case ActionType, ActionKeyTap, ActionClick, ActionRightClick:
		default:
			return fmt.Errorf("%w: expected_focus is not supported for this action", ErrInvalidParameter)
		}
		if err := ValidateFocusToken(c.ExpectedFocus); err != nil {
			return err
		}
	}
	if c.RequiresGeometry() && c.ExpectedGeneration == nil {
		return fmt.Errorf("%w: expected_generation is required", ErrGeometryRequired)
	}
	if c.ExpectedGeneration != nil && !c.RequiresGeometry() {
		return fmt.Errorf("%w: expected_generation is not supported for this action", ErrInvalidParameter)
	}
	if (c.Action == ActionType || c.Action == ActionKeyTap) && (c.hasX || c.hasY || c.X != 0 || c.Y != 0) {
		return fmt.Errorf("%w: coordinates are not supported for this action", ErrInvalidParameter)
	}
	if (c.Action == ActionClick || c.Action == ActionRightClick) && !c.HasTarget() && (c.X != 0 || c.Y != 0) {
		return fmt.Errorf("%w: coordinates require explicit target presence", ErrInvalidParameter)
	}
	return c.validateBase(limits, true)
}

func (c Command) validateScrollV2(limits Limits) error {
	if c.HasExpectedFocus() {
		return fmt.Errorf("%w: expected_focus is not supported for scroll", ErrInvalidParameter)
	}
	if !c.hasDX || !c.hasDY {
		return fmt.Errorf("%w: scroll requires explicit dx and dy", ErrInvalidParameter)
	}
	if c.hasValue || c.Value != "" {
		return fmt.Errorf("%w: value is not supported for scroll", ErrInvalidParameter)
	}
	if c.hasX || c.hasY || c.X != 0 || c.Y != 0 {
		return fmt.Errorf("%w: coordinates are not supported for scroll", ErrInvalidParameter)
	}
	if c.ExpectedGeneration != nil {
		return fmt.Errorf("%w: expected_generation is not supported for scroll", ErrInvalidParameter)
	}
	return ValidateScrollMagnitude(c.DX, c.DY, limits.MaxScrollMagnitude)
}

// NewMoveCommand builds a v2 move with explicit coordinates and generation.
func NewMoveCommand(x, y int, generation uint64) Command {
	command := Command{Action: ActionMoveMouse}
	command.SetTarget(x, y)
	command.SetExpectedGeneration(generation)
	return command
}

// NewScrollCommand builds a v2 wheel-detent scroll with explicit deltas.
func NewScrollCommand(dx, dy int) Command {
	command := Command{Action: ActionScroll}
	command.SetScroll(dx, dy)
	return command
}

// EffectiveScrollLimit returns the configured limit, capped by the absolute
// hard ceiling. Zero or an oversized configured value means the hard ceiling.
func EffectiveScrollLimit(configured int) int {
	if configured <= 0 || configured > MaxScrollMagnitudeHardLimit {
		return MaxScrollMagnitudeHardLimit
	}
	return configured
}

// ScrollMagnitude returns abs(dx)+abs(dy) without integer overflow. It rejects
// the minimum signed integer, both-zero deltas and any total above the hard
// ceiling.
func ScrollMagnitude(dx, dy int) (int, error) {
	absDX, err := absDetent(dx)
	if err != nil {
		return 0, err
	}
	absDY, err := absDetent(dy)
	if err != nil {
		return 0, err
	}
	maxInt := int(^uint(0) >> 1)
	if absDX > maxInt-absDY {
		return 0, fmt.Errorf("%w: scroll magnitude overflows", ErrInvalidParameter)
	}
	total := absDX + absDY
	if total == 0 {
		return 0, fmt.Errorf("%w: scroll deltas must not both be zero", ErrInvalidParameter)
	}
	if total > MaxScrollMagnitudeHardLimit {
		return 0, fmt.Errorf("%w: scroll magnitude %d exceeds %d", ErrInvalidParameter, total, MaxScrollMagnitudeHardLimit)
	}
	return total, nil
}

// ValidateScrollMagnitude checks the positive magnitude against the effective
// deployment limit.
func ValidateScrollMagnitude(dx, dy, configuredLimit int) error {
	total, err := ScrollMagnitude(dx, dy)
	if err != nil {
		return err
	}
	if limit := EffectiveScrollLimit(configuredLimit); total > limit {
		return fmt.Errorf("%w: scroll magnitude %d exceeds %d", ErrInvalidParameter, total, limit)
	}
	return nil
}

func absDetent(value int) (int, error) {
	minInt := -int(^uint(0)>>1) - 1
	if value == minInt {
		return 0, fmt.Errorf("%w: scroll delta is outside the supported range", ErrInvalidParameter)
	}
	if value < 0 {
		return -value, nil
	}
	return value, nil
}

// SetTarget marks the command as carrying an explicit target coordinate.
func (c *Command) SetTarget(x, y int) {
	c.X = x
	c.Y = y
	c.hasX = true
	c.hasY = true
}

// ClearTarget removes target-coordinate metadata while preserving the raw
// fields. It is used by the v1 adapter, where click coordinates are ignored.
func (c *Command) ClearTarget() {
	c.hasX = false
	c.hasY = false
}

const (
	minInt32 = -1 << 31
	maxInt32 = 1<<31 - 1
)

// Validate checks the action and parameters without deployment limits.
func (c Command) Validate() error {
	return c.ValidateWithLimits(Limits{})
}

// ValidateWithLimits checks the action and all statically verifiable
// parameters. It does not validate live geometry or focus.
func (c Command) ValidateWithLimits(limits Limits) error {
	return c.validateBase(limits, false)
}

func (c Command) validateBase(limits Limits, allowFocusGuard bool) error {
	switch c.Action {
	case ActionMoveMouse, ActionClick, ActionRightClick, ActionType, ActionKeyTap:
	default:
		return ErrUnknownAction
	}
	if c.hasDX || c.hasDY || c.DX != 0 || c.DY != 0 {
		return fmt.Errorf("%w: scroll deltas are not supported for this action", ErrInvalidParameter)
	}
	if c.HasExpectedFocus() && !allowFocusGuard {
		return fmt.Errorf("%w: expected_focus is not supported for this command version", ErrInvalidParameter)
	}

	switch c.Action {
	case ActionMoveMouse:
		if c.X < minInt32 || c.X > maxInt32 || c.Y < minInt32 || c.Y > maxInt32 {
			return fmt.Errorf("%w: coordinates exceed native range", ErrInvalidParameter)
		}
	case ActionClick, ActionRightClick:
		if c.HasPartialTarget() {
			return fmt.Errorf("%w: target requires both x and y", ErrInvalidParameter)
		}
		if c.HasTarget() && (c.X < minInt32 || c.X > maxInt32 || c.Y < minInt32 || c.Y > maxInt32) {
			return fmt.Errorf("%w: coordinates exceed native range", ErrInvalidParameter)
		}
	case ActionType:
		if !utf8.ValidString(c.Value) {
			return fmt.Errorf("%w: text is not valid UTF-8", ErrInvalidParameter)
		}
		if strings.IndexByte(c.Value, 0) >= 0 {
			return fmt.Errorf("%w: text contains NUL", ErrInvalidParameter)
		}
		if limits.MaxTextBytes > 0 && len(c.Value) > limits.MaxTextBytes {
			return fmt.Errorf("%w: text exceeds %d bytes", ErrInvalidParameter, limits.MaxTextBytes)
		}
		if limits.PrintableASCII {
			for _, r := range c.Value {
				if r < 0x20 || r > 0x7e {
					return fmt.Errorf("%w: text contains an unsupported character", ErrInvalidParameter)
				}
			}
		}
	case ActionKeyTap:
		if _, ok := NormalizeKey(c.Value); !ok {
			return ErrInvalidKey
		}
	}
	return nil
}

// keyAliases is the conservative tap allow-list. It intentionally excludes
// modifiers, chords and arbitrary key names.
var keyAliases = func() map[string]string {
	aliases := map[string]string{
		"enter":     "enter",
		"return":    "enter",
		"tab":       "tab",
		"esc":       "esc",
		"escape":    "esc",
		"space":     "space",
		"backspace": "backspace",
		"delete":    "delete",
		"up":        "up",
		"down":      "down",
		"left":      "left",
		"right":     "right",
		"home":      "home",
		"end":       "end",
		"pageup":    "pageup",
		"pagedown":  "pagedown",
	}
	for r := 'a'; r <= 'z'; r++ {
		key := string(r)
		aliases[key] = key
	}
	for r := '0'; r <= '9'; r++ {
		key := string(r)
		aliases[key] = key
	}
	for i := 1; i <= 12; i++ {
		key := fmt.Sprintf("f%d", i)
		aliases[key] = key
	}
	return aliases
}()

// NormalizeKey returns the canonical allow-listed key name.
func NormalizeKey(key string) (string, bool) {
	canonical, ok := keyAliases[strings.ToLower(strings.TrimSpace(key))]
	return canonical, ok
}

// DecodeCommand strictly decodes exactly one command object. Field names are
// matched case-insensitively for compatibility with the original client, but
// duplicate fields, unknown fields, multiple JSON values and trailing data are
// rejected. It reads from r until the command is complete or an error occurs,
// so callers should bound r when the input is untrusted.
func DecodeCommand(r io.Reader) (Command, error) {
	if r == nil {
		return Command{}, fmt.Errorf("decode command: nil reader")
	}

	decoder := json.NewDecoder(r)
	token, err := decoder.Token()
	if err != nil {
		return Command{}, fmt.Errorf("decode command: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return Command{}, fmt.Errorf("decode command: expected a JSON object")
	}

	var command Command
	seen := make(map[string]struct{}, 4)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return Command{}, fmt.Errorf("decode command field: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return Command{}, fmt.Errorf("decode command: field name is not a string")
		}
		normalized := strings.ToLower(key)
		if _, exists := seen[normalized]; exists {
			return Command{}, fmt.Errorf("decode command: duplicate field %q", key)
		}
		seen[normalized] = struct{}{}

		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
		}
		raw = bytes.TrimSpace(raw)
		if bytes.Equal(raw, []byte("null")) {
			return Command{}, fmt.Errorf("decode command field %q: null is not allowed", key)
		}

		switch normalized {
		case "action":
			value, err := decodeJSONString(raw)
			if err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.Action = Action(value)
		case "value":
			value, err := decodeJSONString(raw)
			if err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.Value = value
			command.hasValue = true
		case "x":
			if err := json.Unmarshal(raw, &command.X); err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.hasX = true
		case "y":
			if err := json.Unmarshal(raw, &command.Y); err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.hasY = true
		case "dx":
			if err := json.Unmarshal(raw, &command.DX); err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.hasDX = true
		case "dy":
			if err := json.Unmarshal(raw, &command.DY); err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.hasDY = true
		case "expected_generation":
			var generation uint64
			if err := json.Unmarshal(raw, &generation); err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.ExpectedGeneration = &generation
		case "expected_focus":
			value, err := decodeJSONString(raw)
			if err != nil {
				return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
			}
			command.ExpectedFocus = value
			command.hasExpectedFocus = true
		default:
			return Command{}, fmt.Errorf("decode command: unknown field %q", key)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return Command{}, fmt.Errorf("decode command: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return Command{}, fmt.Errorf("decode command: more than one JSON value")
		}
		return Command{}, fmt.Errorf("decode command trailing data: %w", err)
	}
	return command, nil
}

func decodeJSONString(raw []byte) (string, error) {
	if err := validateJSONString(raw); err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}

// validateJSONString checks raw UTF-8 and escape sequences, including paired
// surrogate handling, before encoding/json can silently replace them with
// U+FFFD. A genuine U+FFFD character remains valid.
func validateJSONString(raw []byte) error {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return fmt.Errorf("expected a JSON string")
	}
	if !utf8.Valid(raw) {
		return fmt.Errorf("string contains invalid UTF-8")
	}
	for i := 1; i < len(raw)-1; i++ {
		b := raw[i]
		if b < 0x20 {
			return fmt.Errorf("string contains an unescaped control character")
		}
		if b != '\\' {
			continue
		}
		i++
		if i >= len(raw)-1 {
			return fmt.Errorf("string contains a truncated escape")
		}
		switch raw[i] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			if i+4 >= len(raw)-1 {
				return fmt.Errorf("string contains a truncated Unicode escape")
			}
			code, err := parseHex4(raw, i+1)
			if err != nil {
				return err
			}
			i += 4
			if code >= 0xD800 && code <= 0xDBFF {
				if i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
					return fmt.Errorf("string contains an unpaired high surrogate")
				}
				low, err := parseHex4(raw, i+3)
				if err != nil {
					return err
				}
				if low < 0xDC00 || low > 0xDFFF {
					return fmt.Errorf("string contains an unpaired high surrogate")
				}
				i += 6
			} else if code >= 0xDC00 && code <= 0xDFFF {
				return fmt.Errorf("string contains an unpaired low surrogate")
			}
		default:
			return fmt.Errorf("string contains an invalid escape")
		}
	}
	return nil
}

func parseHex4(raw []byte, start int) (rune, error) {
	if start < 0 || start+4 > len(raw) {
		return 0, fmt.Errorf("truncated Unicode escape")
	}
	value, err := strconv.ParseUint(string(raw[start:start+4]), 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid Unicode escape")
	}
	return rune(value), nil
}

// BatchRequest is an ordered list of commands executed as one request.
type BatchRequest struct {
	Commands []Command `json:"commands"`
}

// Validate checks that the batch is non-empty and every command is supported.
func (b BatchRequest) Validate() error {
	return b.ValidateWithLimits(Limits{})
}

// ValidateWithLimits validates every command with deployment limits.
func (b BatchRequest) ValidateWithLimits(limits Limits) error {
	if len(b.Commands) == 0 {
		return ErrEmptyBatch
	}
	for i := range b.Commands {
		if err := b.Commands[i].ValidateWithLimits(limits); err != nil {
			return fmt.Errorf("command %d: %w", i, err)
		}
	}
	return nil
}

// ValidateV2 validates every command with the v2 geometry contract.
func (b BatchRequest) ValidateV2() error {
	return b.ValidateV2WithLimits(Limits{})
}

// ValidateV2WithLimits validates every command with the v2 contract and limits.
func (b BatchRequest) ValidateV2WithLimits(limits Limits) error {
	if len(b.Commands) == 0 {
		return ErrEmptyBatch
	}
	for i := range b.Commands {
		if err := b.Commands[i].ValidateV2WithLimits(limits); err != nil {
			return fmt.Errorf("command %d: %w", i, err)
		}
	}
	return nil
}

// DecodeBatch strictly decodes exactly one batch object with one commands
// array. Each command is decoded with the same strict rules as DecodeCommand.
func DecodeBatch(r io.Reader) (BatchRequest, error) {
	if r == nil {
		return BatchRequest{}, fmt.Errorf("decode batch: nil reader")
	}

	decoder := json.NewDecoder(r)
	token, err := decoder.Token()
	if err != nil {
		return BatchRequest{}, fmt.Errorf("decode batch: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return BatchRequest{}, fmt.Errorf("decode batch: expected a JSON object")
	}

	var rawCommands []json.RawMessage
	seen := make(map[string]struct{}, 1)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch field: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return BatchRequest{}, fmt.Errorf("decode batch: field name is not a string")
		}
		normalized := strings.ToLower(key)
		if _, exists := seen[normalized]; exists {
			return BatchRequest{}, fmt.Errorf("decode batch: duplicate field %q", key)
		}
		seen[normalized] = struct{}{}

		if normalized != "commands" {
			return BatchRequest{}, fmt.Errorf("decode batch: unknown field %q", key)
		}
		if err := decoder.Decode(&rawCommands); err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch field %q: %w", key, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return BatchRequest{}, fmt.Errorf("decode batch: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return BatchRequest{}, fmt.Errorf("decode batch: more than one JSON value")
		}
		return BatchRequest{}, fmt.Errorf("decode batch trailing data: %w", err)
	}

	batch := BatchRequest{Commands: make([]Command, 0, len(rawCommands))}
	for i, raw := range rawCommands {
		command, err := DecodeCommand(bytes.NewReader(raw))
		if err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch command %d: %w", i, err)
		}
		batch.Commands = append(batch.Commands, command)
	}
	return batch, nil
}

// Status identifies a successful response.
type Status string

const (
	// StatusOK marks a successful command or batch.
	StatusOK Status = "ok"
	// StatusFailed marks a command that failed during execution.
	StatusFailed Status = "failed"
	// StatusSkipped marks a command not attempted after an earlier failure.
	StatusSkipped Status = "skipped"
)

// Result is the successful command response body.
type Result struct {
	Status  Status            `json:"status"`
	Outcome *ExecutionOutcome `json:"outcome,omitempty"`
}

// OutcomeStatus is the terminal state of an accepted execution.
type OutcomeStatus string

const (
	OutcomeStatusCompleted   OutcomeStatus = "completed"
	OutcomeStatusFailed      OutcomeStatus = "failed"
	OutcomeStatusTimeout     OutcomeStatus = "timeout"
	OutcomeStatusCancelled   OutcomeStatus = "cancelled"
	OutcomeStatusUnavailable OutcomeStatus = "unavailable"
	OutcomeStatusInProgress  OutcomeStatus = "in_progress"
)

// OutcomeEffect describes whether native side effects may have occurred.
type OutcomeEffect string

const (
	OutcomeEffectNotStarted OutcomeEffect = "not_started"
	OutcomeEffectDispatched OutcomeEffect = "dispatched"
	OutcomeEffectPartial    OutcomeEffect = "partial"
	OutcomeEffectUnknown    OutcomeEffect = "unknown"
)

// ExecutionOutcome is the typed, reconciled result of an accepted request.
// Identity fields bind the result to the instance, lease and request ID that
// produced it. A missing outcome is not evidence that no side effect occurred.
type ExecutionOutcome struct {
	Status          OutcomeStatus `json:"status"`
	Effect          OutcomeEffect `json:"effect"`
	Completed       int           `json:"completed"`
	Total           int           `json:"total"`
	FailedIndex     int           `json:"failed_index"`
	ErrorCode       ErrorCode     `json:"error_code,omitempty"`
	RequestID       string        `json:"request_id,omitempty"`
	InstanceID      string        `json:"instance_id,omitempty"`
	LeaseID         string        `json:"lease_id,omitempty"`
	LeaseGeneration uint64        `json:"lease_generation,omitempty"`
}

// ErrorCode is a stable, machine-readable error identifier.
type ErrorCode string

const (
	ErrorInvalidRequest       ErrorCode = "invalid_request"
	ErrorInvalidAction        ErrorCode = "invalid_action"
	ErrorUnauthorized         ErrorCode = "unauthorized"
	ErrorForbidden            ErrorCode = "forbidden"
	ErrorNotFound             ErrorCode = "not_found"
	ErrorMethodNotAllowed     ErrorCode = "method_not_allowed"
	ErrorUnsupportedMediaType ErrorCode = "unsupported_media_type"
	ErrorRequestTooLarge      ErrorCode = "request_too_large"
	ErrorRateLimited          ErrorCode = "rate_limited"
	ErrorExecutionTimeout     ErrorCode = "execution_timeout"
	ErrorLeaseRequired        ErrorCode = "lease_required"
	ErrorLeaseConflict        ErrorCode = "lease_conflict"
	ErrorLeaseExpired         ErrorCode = "lease_expired"
	ErrorInvalidRequestID     ErrorCode = "invalid_request_id"
	ErrorRequestIDConflict    ErrorCode = "request_id_conflict"
	ErrorStaleGeometry        ErrorCode = "stale_geometry"
	ErrorGeometryRequired     ErrorCode = "geometry_generation_required"
	ErrorStaleFocus           ErrorCode = "stale_focus"
	ErrorInternal             ErrorCode = "internal_error"
	ErrorUnavailable          ErrorCode = "unavailable"
)

// ErrorDetail describes one error response.
type ErrorDetail struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message,omitempty"`
}

// ErrorResponse is the error response body. The HTTP status conveys the class;
// Code is stable across releases.
type ErrorResponse struct {
	Error   ErrorDetail       `json:"error"`
	Outcome *ExecutionOutcome `json:"outcome,omitempty"`
}

// BatchCommandResult is the outcome for one command in a batch.
type BatchCommandResult struct {
	Index  int          `json:"index"`
	Status Status       `json:"status"`
	Error  *ErrorDetail `json:"error,omitempty"`
}

// BatchResult is the response body for an accepted batch. A failed or skipped
// command does not change the HTTP status; the overall Status reports whether
// every command succeeded.
type BatchResult struct {
	Status  Status               `json:"status"`
	Results []BatchCommandResult `json:"results"`
	Outcome *ExecutionOutcome    `json:"outcome,omitempty"`
}
