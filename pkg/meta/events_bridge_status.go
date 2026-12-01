//go:build !noredis
// +build !noredis

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package meta

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Sentinels of the WatchEvents stream closure (add-meta-events-bridge, D-18):
// the message of every sentinel is the stable status message of the closure
// table — codes differ, messages do not, and no errdetails dependency is
// added. The serve loop and the pump return them unwrapped so errors.Is
// reaches the sentinel; the handler maps them to gRPC statuses through
// eventsStatusOf. Two closures are not sentinels: the flag-off answer is the
// delegation to the embedded stub, and a missing session reuses the shared
// "meta-proxy: no session for rpc" of the other session RPCs.
var (
	// ErrEventsProtocolVersion — client speaks a protocol_version this server
	// does not (WatchEventsProtocolVersion is the only one).
	ErrEventsProtocolVersion = errors.New("events: unsupported protocol_version")
	// ErrEventsPermissionDenied — the caller has no View on the mount root.
	ErrEventsPermissionDenied = errors.New("events: mount root not permitted")
	// ErrEventsLimitReached — MaxSubscriptions active subscriptions.
	ErrEventsLimitReached = errors.New("events: subscription limit reached")
	// ErrEventsUnavailable — the outbox stream cannot be served (preload failed,
	// or the bridge is already closed).
	ErrEventsUnavailable = errors.New("events: stream unavailable")
	// ErrEventsCursorRejected — the resume cursor does not classify as
	// replayable; the code (InvalidArgument vs OutOfRange) follows the verdict.
	ErrEventsCursorRejected = errors.New("events: cursor rejected")
	// ErrEventsPermissionRevoked — the permission generation changed since the
	// subscription started.
	ErrEventsPermissionRevoked = errors.New("events: permission revoked")
	// ErrEventsSlowConsumer — the subscriber fell behind the live window
	// (maxLag) or its records were overwritten in the ring.
	ErrEventsSlowConsumer = errors.New("events: slow consumer")
	// ErrEventsSuperseded — a newer stream of the same session replaced this one.
	ErrEventsSuperseded = errors.New("events: superseded by a newer stream")
)

// eventsStatusOf maps a sentinel (or an error wrapping one) to its gRPC
// status: the code from eventsStatusCode, the stable table message from the
// matched sentinel. Unknown errors pass through unchanged: transport failures
// and context.Canceled carry their own gRPC meaning.
func eventsStatusOf(err error) error {
	code := eventsStatusCode(err)
	if code == codes.OK {
		return err
	}
	return status.Error(code, eventsStatusMessage(err))
}

// eventsStatusCode returns the closure-table gRPC code of the matched
// sentinel; codes.OK marks an error that is not a sentinel.
func eventsStatusCode(err error) codes.Code {
	switch {
	case errors.Is(err, ErrEventsProtocolVersion):
		return codes.FailedPrecondition
	case errors.Is(err, ErrEventsPermissionDenied), errors.Is(err, ErrEventsPermissionRevoked):
		return codes.PermissionDenied
	case errors.Is(err, ErrEventsLimitReached), errors.Is(err, ErrEventsSlowConsumer):
		return codes.ResourceExhausted
	case errors.Is(err, ErrEventsSuperseded):
		return codes.Aborted
	case errors.Is(err, ErrEventsUnavailable):
		return codes.Unavailable
	default:
		return codes.OK
	}
}

// eventsStatusMessage returns the stable closure-table message of the matched
// sentinel: the sentinels carry the table text in their messages, so the
// matched one contributes it even when the error was wrapped.
func eventsStatusMessage(err error) string {
	for _, s := range []error{
		ErrEventsProtocolVersion,
		ErrEventsPermissionDenied,
		ErrEventsPermissionRevoked,
		ErrEventsLimitReached,
		ErrEventsSlowConsumer,
		ErrEventsSuperseded,
		ErrEventsUnavailable,
		ErrEventsCursorRejected,
	} {
		if errors.Is(err, s) {
			return s.Error()
		}
	}
	return err.Error()
}

// eventsCursorStatus builds the closure status of a rejected cursor: the
// WatchCursorRejected frame is sent by the handler, the code follows the
// verdict (OutOfRange for an expired cursor, InvalidArgument otherwise) and
// the message is the stable table text.
func eventsCursorStatus(verdict cursorVerdict) error {
	if verdict == cursorExpired {
		return status.Error(codes.OutOfRange, ErrEventsCursorRejected.Error())
	}
	return status.Error(codes.InvalidArgument, ErrEventsCursorRejected.Error())
}
