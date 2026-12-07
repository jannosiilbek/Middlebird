package email

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
)

// BeginTagHistory fences repeated pages inside the same transaction as their receipts.
// Gmail history identifiers are unsigned, increasing, and not necessarily contiguous.
func (b *Batch) BeginTagHistory(ctx context.Context, account, owner string, history uint64) (bool, error) {
	if owner == "" || history == 0 {
		return false, nil
	}
	var last string
	err := b.tx.QueryRowContext(ctx, "SELECT history FROM inbox_tag_checkpoint WHERE account=? AND owner=?", account, owner).Scan(&last)
	if err == nil {
		v, e := strconv.ParseUint(last, 10, 64)
		if e != nil {
			return false, e
		}
		if history <= v {
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	_, err = b.tx.ExecContext(ctx, "INSERT INTO inbox_tag_checkpoint(account,owner,history) VALUES(?,?,?) ON CONFLICT(account,owner) DO UPDATE SET history=excluded.history", account, owner, strconv.FormatUint(history, 10))
	return err == nil, err
}

// ObserveTagAddition records only positive transitions on previously indexed messages.
func (b *Batch) ObserveTagAddition(ctx context.Context, account, id, owner string, added []string) error {
	var seq int64
	var raw string
	err := b.tx.QueryRowContext(ctx, `SELECT m.seq,e.labels FROM email_messages e JOIN messages m ON m.id=e.id WHERE e.account_id=? AND e.id=? AND e.deleted=0 AND m.deleted=0 AND m.from_me=0`, account, id).Scan(&seq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var current []string
	if err = json.Unmarshal([]byte(raw), &current); err != nil {
		return err
	}
	if slices.Contains(current, LabelDraft) || slices.Contains(current, LabelSent) {
		return nil
	}
	var gained []string
	for _, id := range added {
		if id != "" && !slices.Contains(current, id) && !slices.Contains(gained, id) {
			gained = append(gained, id)
		}
	}
	if len(gained) == 0 {
		return nil
	}
	data, err := json.Marshal(gained)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, "INSERT INTO inbox_tag_events(message_seq,owner,tag_ids) VALUES(?,?,?)", seq, owner, string(data))
	return err
}
