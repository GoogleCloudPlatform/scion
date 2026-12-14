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

package hubclient

import (
	"context"
	"net/url"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ConversionAdoptionRequest is the request payload for adopting or reverting
// suspended agents during `scion runtime-broker convert` (ptone/scion#11760).
type ConversionAdoptionRequest struct {
	FlatBrokerID          string   `json:"flatBrokerId"`
	FlatRuntimeTargetID   string   `json:"flatRuntimeTargetId"`
	FlatRuntimeTargetType string   `json:"flatRuntimeTargetType"`
	AgentIDs              []string `json:"agentIds"`
}

// ConversionAdoptionApplyResponse is returned by ApplyConversionAdoption.
type ConversionAdoptionApplyResponse struct {
	Adopted       []string `json:"adopted"`
	AlreadyPinned []string `json:"alreadyPinned"`
}

// ConversionAdoptionRollbackResponse is returned by RollbackConversionAdoption.
type ConversionAdoptionRollbackResponse struct {
	Reverted        []string `json:"reverted"`
	AlreadyUnpinned []string `json:"alreadyUnpinned"`
}

// RuntimeBrokerConversionAdopter is implemented by the RuntimeBrokerService
// values this package returns. Like RuntimeBrokerSettingsGetter it is a
// separate interface so existing implementations outside this package keep
// compiling.
type RuntimeBrokerConversionAdopter interface {
	ApplyConversionAdoption(ctx context.Context, legacyBrokerID string, req *ConversionAdoptionRequest) (*ConversionAdoptionApplyResponse, error)
	RollbackConversionAdoption(ctx context.Context, legacyBrokerID string, req *ConversionAdoptionRequest) (*ConversionAdoptionRollbackResponse, error)
}

// ApplyConversionAdoption CAS-repins suspended agents from legacyBrokerID to
// the target flat Runtime Broker.
func (s *runtimeBrokerService) ApplyConversionAdoption(ctx context.Context, legacyBrokerID string, req *ConversionAdoptionRequest) (*ConversionAdoptionApplyResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/runtime-brokers/"+url.PathEscape(legacyBrokerID)+"/conversion-adoption/apply", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ConversionAdoptionApplyResponse](resp)
}

// RollbackConversionAdoption CAS-reverts adopted suspended agents from the flat
// Runtime Broker back to unpinned legacyBrokerID.
func (s *runtimeBrokerService) RollbackConversionAdoption(ctx context.Context, legacyBrokerID string, req *ConversionAdoptionRequest) (*ConversionAdoptionRollbackResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/runtime-brokers/"+url.PathEscape(legacyBrokerID)+"/conversion-adoption/rollback", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ConversionAdoptionRollbackResponse](resp)
}
