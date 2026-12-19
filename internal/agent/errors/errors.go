// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

const (
	CLIENT_ERROR = 1
	SERVER_ERROR = 2

	BAD_REQUEST = 101
	// General-purpose errors
	NOT_FOUND            = 201
	ALREADY_EXISTS       = 202
	REDIS_HSET_FAIL      = 203
	REDIS_HGET_FAIL      = 204
	REDIS_KEY_CHECK_FAIL = 205

	// Transaction outcomes of a SwitchConfig generation.
	// CONFIRMATION_REQUIRED: applied and verified; send the same generation
	// again over a new connection before the deadline to confirm it.
	CONFIRMATION_REQUIRED = 301
	// ROLLED_BACK: the generation was rolled back and is latched as failed
	// until the generation changes.
	ROLLED_BACK = 302
	// OWNERSHIP_REFUSED: the switch's ownership rules refused the entry: it
	// writes an observed key or a field of a shared key that is not owned.
	OWNERSHIP_REFUSED = 303
	// TRANSACTION_REQUIRED: the request requires the transaction engine
	// (require_transaction) and the agent runs without
	// --switchconfig-transactions. Nothing was written.
	TRANSACTION_REQUIRED = 304
	// NETWORK_OPERATION_PENDING: a pending network journal record that this
	// delivery may not complete blocks the transaction (require_transaction).
	// The agent completes only records of delivered kinds whose object the
	// delivery carries; any other record is left to the recovery of its
	// object (the controller's recovery finalizer, or a later delivery that
	// carries the object). Nothing was written.
	NETWORK_OPERATION_PENDING = 305
	// NOT_READY: the switch was not ready for the entry yet, and nothing of
	// the entry was written: a lock that another writer held past the
	// apply time, an artifact operation that started meanwhile, or a
	// runtime precondition such as a data-plane route that is down. Within
	// a transaction the generation is rolled back without being latched,
	// up to a bound, so that a later delivery applies it again.
	NOT_READY = 306
	// NOT_IN_FLIGHT: the request was confirm-only (confirm_only) and no
	// transaction of its generation whose entries it carries unchanged is in
	// flight, for example because an agent restart rolled it back. Nothing
	// was written; the request is not applied as a new transaction. When
	// the request carried more entries than the transaction it confirmed,
	// the others were not applied either.
	NOT_IN_FLIGHT = 307
)

func NewErrorStatus(code uint32, message string) *agent.Status {
	return &agent.Status{
		Code:    code,
		Message: message,
	}
}

// SwitchletRefusalMessage starts the message of the FailedPrecondition with
// which an agent that runs as switchlet (--switchlet) refuses a
// state-changing gRPC request.
const SwitchletRefusalMessage = "the agent runs as switchlet"
