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

package voice

import "github.com/GoogleCloudPlatform/scion/pkg/voiceproto"

// The sanitizers below map per-turn diagnostic enums onto their closed
// allowlists; anything else is logged as "unknown" so no free-form value can
// reach a structured log line.

func sanitizeTurnInputCategory(c voiceproto.TurnInputCategory) voiceproto.TurnInputCategory {
	switch c {
	case voiceproto.TurnInputAbsent, voiceproto.TurnInputSendShaped, voiceproto.TurnInputNeutral:
		return c
	}
	return "unknown"
}

func sanitizeTurnOp(op voiceproto.TurnOp) voiceproto.TurnOp {
	switch op {
	case voiceproto.TurnOpNone, voiceproto.TurnOpSend, voiceproto.TurnOpDraft, voiceproto.TurnOpClarify,
		voiceproto.TurnOpRead, voiceproto.TurnOpPendingReply, voiceproto.TurnOpHelp,
		voiceproto.TurnOpMemoryPropose, voiceproto.TurnOpMemoryList, voiceproto.TurnOpSpokenPlay,
		voiceproto.TurnOpDirectAnswer:
		return op
	}
	return "unknown"
}

func sanitizeGroundCheck(c voiceproto.GroundCheck) voiceproto.GroundCheck {
	switch c {
	case voiceproto.GroundCheckPass, voiceproto.GroundCheckFail, voiceproto.GroundCheckUnverified,
		voiceproto.GroundCheckNotEvaluated:
		return c
	}
	return voiceproto.GroundCheckNotEvaluated
}

func sanitizeGroundDenial(d voiceproto.GroundDenial) voiceproto.GroundDenial {
	switch d {
	case voiceproto.GroundDenialNone, voiceproto.GroundDenialEvidence, voiceproto.GroundDenialIntent,
		voiceproto.GroundDenialRecipient, voiceproto.GroundDenialBody, voiceproto.GroundDenialOrigin,
		voiceproto.GroundDenialUnknown:
		return d
	}
	return voiceproto.GroundDenialUnknown
}

func sanitizeDispatchOutcome(o voiceproto.TurnDispatchOutcome) voiceproto.TurnDispatchOutcome {
	switch o {
	case voiceproto.TurnDispatchSent, voiceproto.TurnDispatchDenied, voiceproto.TurnDispatchClarify,
		voiceproto.TurnDispatchError:
		return o
	}
	return "unknown"
}

func sanitizeReceiptClass(c voiceproto.ReceiptClass) voiceproto.ReceiptClass {
	switch c {
	case voiceproto.ReceiptClassAccepted, voiceproto.ReceiptClassDenied, voiceproto.ReceiptClassAmbiguous,
		voiceproto.ReceiptClassUnknown:
		return c
	}
	return "unknown"
}

func sanitizeTurnStatus(s voiceproto.TurnStatus) voiceproto.TurnStatus {
	switch s {
	case voiceproto.TurnStatusCompleted, voiceproto.TurnStatusPlanningError, voiceproto.TurnStatusStageError,
		voiceproto.TurnStatusNotExecuted:
		return s
	}
	return "unknown"
}
