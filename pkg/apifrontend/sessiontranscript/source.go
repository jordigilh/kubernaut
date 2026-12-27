/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sessiontranscript

import (
	"context"
	"errors"
	"time"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"

	adksession "google.golang.org/adk/v2/session"
)

// SessionStore narrows the production *session.CRDSessionService to the two
// transcript seams this read consumes (#2903). The concrete service
// satisfies it; tests use in-package stubs.
type SessionStore interface {
	ResolveOwner(ctx context.Context, sessionID string) (string, error)
	GetTranscript(ctx context.Context, req session.TranscriptRequest) (session.TranscriptResult, error)
}

// NewCRDSessionSource adapts the CRDSessionService seams onto the service's
// narrow Source. A nil store yields a Source whose every read fails closed
// unavailable (errStoreUnwired: the spec's "session source unwired" 503),
// never a not-found stand-in.
func NewCRDSessionSource(store SessionStore) Source {
	return &crdSessionSource{store: store}
}

type crdSessionSource struct {
	store SessionStore
}

// errStoreUnwired marks a nil store: the service classifies it unavailable
// (the spec's "session source unwired" 503), never a not-found stand-in.
var errStoreUnwired = errors.New("sessiontranscript: session store is not wired")

func (s *crdSessionSource) ResolveOwner(ctx context.Context, sessionID string) (string, error) {
	if s.store == nil {
		return "", errStoreUnwired
	}
	return s.store.ResolveOwner(ctx, sessionID)
}

func (s *crdSessionSource) ReadEvents(ctx context.Context, sessionID, owner string, after time.Time, tail int, cursor string) ([]adksession.Event, map[string]int, bool, error) {
	if s.store == nil {
		return nil, nil, false, errStoreUnwired
	}
	result, err := s.store.GetTranscript(ctx, session.TranscriptRequest{
		SessionID:       sessionID,
		UserID:          owner,
		After:           after,
		NumRecentEvents: tail,
		Cursor:          cursor,
	})
	return result.Events, result.SeqOffsets, result.Truncated, err
}
