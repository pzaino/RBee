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

package executor

import "errors"

// AdmissionError marks a pre-admission geometry/focus rejection so the HTTP
// boundary can distinguish it from an accepted job's terminal execution
// failure without changing errors.Is behavior.
type AdmissionError struct {
	err error
}

func (e *AdmissionError) Error() string { return e.err.Error() }
func (e *AdmissionError) Unwrap() error { return e.err }

type admissionRejection interface {
	admissionRejected()
}

func (e *AdmissionError) admissionRejected() {}

func wrapAdmission(err error) error {
	if err == nil {
		return nil
	}
	return &AdmissionError{err: err}
}

// IsAdmissionRejected reports whether err is a pre-admission rejection marker.
func IsAdmissionRejected(err error) bool {
	var marker admissionRejection
	return errors.As(err, &marker)
}
