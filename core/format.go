package core

import (
	"encoding/json"
	"errors"
	"fmt"
)

// The ledgers from before v0.1.0 had these versions too. So the next version of
// a proposal is 4, and the next one of an apply record 3 (ADR 0020).
const (
	lastProposalVersionBefore = 3
	lastApplyVersionBefore    = 2
)

// ErrLedgerFromBefore refuses a ledger from before ubx v0.1.0.
var ErrLedgerFromBefore = errors.New("this ledger is from before ubx v0.1.0, and ubx can't read it. ubx changed nothing in it. Begin a new ledger in another directory")

// checkVersion refuses raw, a proposal or an apply record of a ledger, if its
// schema_version is not now. It goes before anything else that reads raw, because
// another version can have the same fields in another form. newer is the error for
// one that a newer ubx wrote.
func checkVersion(raw []byte, now, lastBefore int64, newer error) error {
	var v struct {
		SchemaVersion int64 `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil // the caller says what is wrong with it
	}
	switch {
	case v.SchemaVersion == now:
		return nil
	case v.SchemaVersion > lastBefore:
		return fmt.Errorf("%w: its schema_version is %d, and this ubx reads %d. This does not mean that somebody changed the ledger, and nothing was applied. Upgrade ubx and run the command again", newer, v.SchemaVersion, now)
	}
	return ErrLedgerFromBefore
}

// CheckVersion refuses l if its newest entry is one that this ubx does not read:
// from before v0.1.0, or of a newer ubx. It is for what works on a ledger without
// reading its entries.
func (l *Ledger) CheckVersion() error {
	head, err := l.Head()
	if err != nil || head == "" {
		return nil // no entry says a version
	}
	if _, err = l.Read(head); errors.Is(err, ErrLedgerFromBefore) || errors.Is(err, ErrLedgerEntryNewerFormat) {
		return err
	}
	return nil
}
