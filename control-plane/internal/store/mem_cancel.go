package store

// mem_cancel.go — the in-memory counterpart of postgres_cancel.go (migration 0020, ADR-0023). It mirrors what Postgres does, INCLUDING the rules that
// make a cancelled item final (a fake laxer than the real store is how a defect stays invisible to the suite), and holds m.mu for the whole of each
// operation, which is the in-memory form of "one transaction" and "one statement". The job row's lock, which orders the cancel against a requeue
// and a reclaim on Postgres, is the single mutex here: the three can never overlap, so each of them sees the other's committed effect.

import (
	"context"
	"time"

	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// jobCancelledLocked reports whether jobID names a cancelled job. A work item with no job (jobID "") is never cancelled. m.mu must be held.
func (m *MemStore) jobCancelledLocked(jobID string) bool {
	if jobID == "" {
		return false
	}
	j, ok := m.jobs[jobID]
	return ok && !j.CancelledAt.IsZero()
}

// cancelItemLocked makes w terminal and free: status cancelled, plaintext purged, lease cleared (what the SQL does). m.mu must be held; the caller
// stores the returned row.
func cancelItemLocked(w WorkItemRow, at time.Time) WorkItemRow {
	w.Status = vocab.StatusCancelled
	w.SettledAt = at
	w.AddrCiphertext = nil
	w.LockedBy = ""
	w.LockedAt = time.Time{}
	w.LastReason = vocab.ReasonCancelledByCaller
	return w
}

// CancelJob: see Store.CancelJob.
func (m *MemStore) CancelJob(_ context.Context, jobID, ownerUserID string) (vocab.CancelOutcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobOwnedBy(jobID, ownerUserID)
	if !ok {
		return "", false, nil // no such job, or not yours: indistinguishable by design
	}
	outcome := vocab.CancelAlreadyCancelled
	if j.CancelledAt.IsZero() {
		complete := true
		for _, w := range m.workItems {
			if w.JobID == jobID && !isFinalWorkItemStatus(w.Status) {
				complete = false
				break
			}
		}
		if complete {
			return vocab.CancelAlreadyComplete, true, nil // nothing to cancel, nothing written, the job is NOT marked cancelled
		}
		j.CancelledAt = m.now().UTC()
		m.jobs[jobID] = j
		outcome = vocab.CancelCancelled
	}
	for id, w := range m.workItems {
		if w.JobID == jobID && (w.Status == "ready" || w.Status == "waiting_retry") {
			m.workItems[id] = cancelItemLocked(w, m.now().UTC())
		}
	}
	return outcome, true, nil
}

// ReleaseCancelledWorkItem: see Store.ReleaseCancelledWorkItem.
func (m *MemStore) ReleaseCancelledWorkItem(_ context.Context, itemID, workerID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.workItems[itemID]
	if !ok || w.LockedBy != workerID || w.Status != "in_flight" || !m.jobCancelledLocked(w.JobID) {
		return false, nil
	}
	m.workItems[itemID] = cancelItemLocked(w, m.now().UTC())
	return true, nil
}

// isFinalWorkItemStatus reports whether a work item can no longer change: settled, dead, or (0020) cancelled. It is the Mem form of the SQL's
// `status NOT IN ('settled','dead','cancelled')`.
func isFinalWorkItemStatus(s string) bool {
	return s == "settled" || s == "dead" || s == vocab.StatusCancelled
}
