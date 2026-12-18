package store

import (
	"fmt"
)

// CopyThreadConversation copies durable turns and messages from srcThreadID into
// dstThreadID in chronological order, optionally stopping inclusively at
// upToMessageID. Fresh turn and message IDs are minted so the forked thread is
// completely independent of the source thread. Returns the number of copied
// messages and the last source message ID included (empty if source had none).
func (d *DB) CopyThreadConversation(srcThreadID, dstThreadID, upToMessageID string) (int, string, error) {
	srcTurns := d.ListTurns(srcThreadID)
	srcMsgs := d.ListMessages(srcThreadID)

	// Filter messages up to upToMessageID (inclusive) if specified.
	var msgs []Message
	cutoffID := ""
	if upToMessageID != "" {
		found := false
		for _, m := range srcMsgs {
			msgs = append(msgs, m)
			if m.ID == upToMessageID {
				cutoffID = m.ID
				found = true
				break
			}
		}
		if !found {
			return 0, "", NotFound("message " + upToMessageID + " in thread " + srcThreadID)
		}
	} else {
		msgs = srcMsgs
		if len(msgs) > 0 {
			cutoffID = msgs[len(msgs)-1].ID
		}
	}
	if len(msgs) == 0 {
		return 0, "", nil
	}

	neededTurns := map[string]bool{}
	for _, m := range msgs {
		if m.TurnID != "" {
			neededTurns[m.TurnID] = true
		}
	}

	// Pre-mint IDs before opening the transaction (nextID uses its own mutex).
	turnIDMap := map[string]string{}
	var turnsToCopy []Turn
	for _, t := range srcTurns {
		if !neededTurns[t.ID] {
			continue
		}
		newID, err := d.nextID("u")
		if err != nil {
			return 0, "", err
		}
		turnIDMap[t.ID] = newID
		turnsToCopy = append(turnsToCopy, t)
	}
	msgIDs := make([]string, len(msgs))
	for i := range msgs {
		newID, err := d.nextID("m")
		if err != nil {
			return 0, "", err
		}
		msgIDs[i] = newID
	}

	tx, err := d.db.Begin()
	if err != nil {
		return 0, "", Fault{Op: "copy thread conversation", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	for _, t := range turnsToCopy {
		newTurnID := turnIDMap[t.ID]
		state := t.State
		if state == "running" {
			state = "finished"
		}
		if _, err := tx.Exec(
			`INSERT INTO turns(id, thread_id, session_id, endpoint_id, model, effort, access_mode, state, started_at, finished_at, harness_id, harness_version, stop_reason, harness_route)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			newTurnID, dstThreadID, nil, t.EndpointID, t.Model, nullStr(t.Effort), t.AccessMode, state, t.StartedAt, nullStr(t.FinishedAt),
			nullStr(t.HarnessID), nullStr(t.HarnessVersion), nullStr(t.StopReason), nullStr(t.HarnessRoute),
		); err != nil {
			return 0, "", Fault{Op: fmt.Sprintf("copy turn %s", t.ID), Err: err}
		}
	}

	for i, m := range msgs {
		newTurnID := turnIDMap[m.TurnID]
		if newTurnID == "" && len(turnsToCopy) > 0 {
			newTurnID = turnIDMap[turnsToCopy[0].ID]
		}
		if _, err := tx.Exec(
			`INSERT INTO messages(id, thread_id, turn_id, role, text, attachments_json, created_at)
			 VALUES(?,?,?,?,?,?,?)`,
			msgIDs[i], dstThreadID, newTurnID, m.Role, m.Text, nullStr(m.AttachmentsJSON), m.CreatedAt,
		); err != nil {
			return 0, "", Fault{Op: fmt.Sprintf("copy message %s", m.ID), Err: err}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, "", Fault{Op: "copy thread conversation commit", Err: err}
	}
	return len(msgs), cutoffID, nil
}
