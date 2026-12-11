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

package api

// LeaseHeader identifies the exclusive desktop lease for a management request.
const LeaseHeader = "X-RBee-Lease-ID"

// LeaseDescriptor is the public representation of an exclusive desktop lease.
type LeaseDescriptor struct {
	LeaseID    string `json:"lease_id"`
	DesktopID  string `json:"desktop_id"`
	InstanceID string `json:"instance_id"`
	Generation uint64 `json:"generation"`
	State      string `json:"state"`
	ExpiresAt  string `json:"expires_at"`
}

// Capabilities is the static management capability response.
type Capabilities struct {
	InstanceID      string   `json:"instance_id"`
	DesktopID       string   `json:"desktop_id"`
	APIVersions     []string `json:"api_versions"`
	Actions         []string `json:"actions"`
	PrintableASCII  bool     `json:"printable_ascii"`
	LeaseManagement bool     `json:"lease_management"`
}
