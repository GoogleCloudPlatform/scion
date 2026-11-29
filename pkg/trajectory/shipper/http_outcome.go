// Copyright 2026 Google LLC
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

package shipper

import (
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// MapHTTPStatusToShipResult maps a Hub trajectory prepare/commit HTTP status
// code and machine error code onto the ShipResult outcome contract.
//
// Shared by both in-container sciontool shipping (pkg/sciontool/hub) and
// Runtime Broker harvest (pkg/runtimebroker/harvest) so terminal conflict
// (409 segment_conflict / segment_object_conflict) and policy refusal mappings
// never drift.
func MapHTTPStatusToShipResult(statusCode int, code, message string, err error) (ShipResult, error) {
	msg := code
	if msg == "" {
		msg = message
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}

	switch statusCode {
	case http.StatusNotFound:
		return ShipResult{
			Outcome:    OutcomeCaptureUnavailable,
			Message:    msg,
			HTTPStatus: statusCode,
		}, nil

	case http.StatusConflict:
		return ShipResult{
			Outcome:    OutcomeConflict,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err

	case http.StatusBadRequest:
		return ShipResult{
			Outcome:    OutcomeRejected,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err

	case http.StatusRequestEntityTooLarge:
		if code == telemetrycontract.TrajectoryErrRunCapExceeded {
			return ShipResult{
				Outcome:    OutcomeRunCapExceeded,
				Message:    msg,
				HTTPStatus: statusCode,
			}, nil
		}
		return ShipResult{
			Outcome:    OutcomeRejected,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err

	case http.StatusForbidden:
		if code == telemetrycontract.TrajectoryErrCaptureDisabled ||
			code == telemetrycontract.TrajectoryErrCaptureMetadataOnly {
			return ShipResult{
				Outcome:    OutcomePolicyRefused,
				Message:    code,
				HTTPStatus: statusCode,
			}, nil
		}
		return ShipResult{
			Outcome:    OutcomeRetryable,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err

	case http.StatusGone, http.StatusUnprocessableEntity:
		return ShipResult{
			Outcome:    OutcomeRetryable,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err

	default:
		return ShipResult{
			Outcome:    OutcomeRetryable,
			Message:    msg,
			HTTPStatus: statusCode,
		}, err
	}
}
