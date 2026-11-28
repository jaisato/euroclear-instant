package recon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
)

// StatementFetcher retrieves the receiving PSP's camt.053 settlement statement.
type StatementFetcher interface {
	FetchStatement(ctx context.Context) (banksim.Camt053Statement, error)
}

// Engine executes 24/7 liquidity calculations and ledger-vs-bank reconciliation.
type Engine struct {
	pool    *pgxpool.Pool
	ledger  *ledger.Store
	fetcher StatementFetcher
	now     func() time.Time
}

// NewEngine creates a reconciliation Engine backed by pool and fetcher.
func NewEngine(pool *pgxpool.Pool, ls *ledger.Store, fetcher StatementFetcher) *Engine {
	return &Engine{
		pool:    pool,
		ledger:  ls,
		fetcher: fetcher,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

type ledgerPayment struct {
	ID          uuid.UUID
	UETR        uuid.UUID
	EndToEndID  string
	AmountMinor int64
	Status      string
}

// LiquidityPosition computes the live 24/7 liquidity summary and verifies
// accounting invariants against PostgreSQL.
func (e *Engine) LiquidityPosition(ctx context.Context) (LiquidityPosition, error) {
	pos, _, err := e.snapshotState(ctx, false)
	return pos, err
}

// RunOnce fetches the receiving PSP's camt.053 statement, snapshots PostgreSQL
// payments and 24/7 liquidity, detects all reconciliation breaks, and persists
// the run and breaks atomically.
func (e *Engine) RunOnce(ctx context.Context) (Report, error) {
	if e == nil || e.pool == nil || e.ledger == nil {
		return Report{}, errors.New("recon: engine database dependencies not configured")
	}
	if e.fetcher == nil {
		return Report{}, errors.New("recon: statement fetcher not configured")
	}

	startedAt := e.now()
	stmt, err := e.fetcher.FetchStatement(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("recon: fetch camt.053 statement: %w", err)
	}

	pos, ledgerRows, err := e.snapshotState(ctx, true)
	if err != nil {
		return Report{}, err
	}

	runID := uuid.New()
	completedAt := e.now()
	run, breaks := reconcile(runID, startedAt, completedAt, ledgerRows, stmt, pos)

	if err := e.persistRun(ctx, run, breaks); err != nil {
		return Report{}, err
	}

	recent, err := e.listRecentRuns(ctx, 20)
	if err != nil {
		return Report{}, err
	}
	return Report{
		LatestRun:  &run,
		Breaks:     breaks,
		Liquidity:  pos,
		RecentRuns: recent,
	}, nil
}

// LatestReport returns the most recent persisted reconciliation run, its breaks,
// recent history, and a fresh 24/7 liquidity position snapshot.
func (e *Engine) LatestReport(ctx context.Context) (Report, error) {
	pos, err := e.LiquidityPosition(ctx)
	if err != nil {
		return Report{}, err
	}
	recent, err := e.listRecentRuns(ctx, 20)
	if err != nil {
		return Report{}, err
	}
	rep := Report{
		Breaks:     make([]Break, 0),
		Liquidity:  pos,
		RecentRuns: recent,
	}
	if len(recent) > 0 {
		latest := recent[0]
		rep.LatestRun = &latest
		breaks, err := e.listBreaksForRun(ctx, latest.ID)
		if err != nil {
			return Report{}, err
		}
		rep.Breaks = breaks
	}
	return rep, nil
}

func (e *Engine) snapshotState(ctx context.Context, loadPayments bool) (LiquidityPosition, []ledgerPayment, error) {
	if e == nil || e.pool == nil || e.ledger == nil {
		return LiquidityPosition{}, nil, errors.New("recon: engine database dependencies not configured")
	}
	tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return LiquidityPosition{}, nil, fmt.Errorf("recon: begin snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	pos, err := queryLiquidityTx(ctx, tx, e.now())
	if err != nil {
		return LiquidityPosition{}, nil, err
	}
	var ledgerRows []ledgerPayment
	if loadPayments {
		ledgerRows, err = queryPaymentsTx(ctx, tx)
		if err != nil {
			return LiquidityPosition{}, nil, err
		}
	}
	_ = tx.Rollback(ctx)

	inv, err := e.ledger.VerifyInvariants(ctx)
	if err != nil {
		return LiquidityPosition{}, nil, fmt.Errorf("recon: verify invariants: %w", err)
	}
	pos.InvariantsOK = inv.OK()
	return pos, ledgerRows, nil
}

func reconcile(
	runID uuid.UUID,
	startedAt, completedAt time.Time,
	ledgerPayments []ledgerPayment,
	stmt banksim.Camt053Statement,
	pos LiquidityPosition,
) (Run, []Break) {
	byUETR := make(map[uuid.UUID]ledgerPayment, len(ledgerPayments))
	var ledgerSettledCount int
	var ledgerSettledMinor int64
	for _, p := range ledgerPayments {
		byUETR[p.UETR] = p
		if p.Status == "settled" {
			ledgerSettledCount++
			ledgerSettledMinor += p.AmountMinor
		}
	}

	bankByUETR := make(map[uuid.UUID]banksim.StatementEntry, len(stmt.Entries))
	var bankSettledMinor int64
	breaks := make([]Break, 0)

	for _, entry := range stmt.Entries {
		bankSettledMinor += entry.AmountMinor
		u, err := uuid.Parse(entry.UETR)
		if err != nil {
			continue
		}
		bankByUETR[u] = entry

		lp, exists := byUETR[u]
		bankAmt := entry.AmountMinor
		if !exists {
			breaks = append(breaks, Break{
				ID:              uuid.New(),
				RunID:           runID,
				UETR:            u,
				EndToEndID:      entry.EndToEndID,
				BreakType:       BreakMissingInLedger,
				BankAmountMinor: &bankAmt,
				Details: map[string]any{
					"creditor_iban": entry.CreditorIBAN,
					"creditor_bic":  entry.CreditorBIC,
				},
				CreatedAt: completedAt,
			})
			continue
		}
		ledgerAmt := lp.AmountMinor
		if lp.Status != "settled" {
			breaks = append(breaks, Break{
				ID:                uuid.New(),
				RunID:             runID,
				UETR:              u,
				EndToEndID:        lp.EndToEndID,
				BreakType:         BreakStatusMismatch,
				LedgerAmountMinor: &ledgerAmt,
				BankAmountMinor:   &bankAmt,
				LedgerStatus:      lp.Status,
				Details: map[string]any{
					"expected_status": "settled",
					"actual_status":   lp.Status,
				},
				CreatedAt: completedAt,
			})
			continue
		}
		if lp.AmountMinor != entry.AmountMinor {
			breaks = append(breaks, Break{
				ID:                uuid.New(),
				RunID:             runID,
				UETR:              u,
				EndToEndID:        lp.EndToEndID,
				BreakType:         BreakAmountMismatch,
				LedgerAmountMinor: &ledgerAmt,
				BankAmountMinor:   &bankAmt,
				LedgerStatus:      lp.Status,
				Details: map[string]any{
					"delta_minor": lp.AmountMinor - entry.AmountMinor,
				},
				CreatedAt: completedAt,
			})
		}
	}

	for _, lp := range ledgerPayments {
		if lp.Status != "settled" {
			continue
		}
		if _, ok := bankByUETR[lp.UETR]; !ok {
			ledgerAmt := lp.AmountMinor
			breaks = append(breaks, Break{
				ID:                uuid.New(),
				RunID:             runID,
				UETR:              lp.UETR,
				EndToEndID:        lp.EndToEndID,
				BreakType:         BreakMissingInBank,
				LedgerAmountMinor: &ledgerAmt,
				LedgerStatus:      lp.Status,
				Details:           map[string]any{},
				CreatedAt:         completedAt,
			})
		}
	}

	sort.Slice(breaks, func(i, j int) bool {
		if breaks[i].UETR != breaks[j].UETR {
			return breaks[i].UETR.String() < breaks[j].UETR.String()
		}
		return breaks[i].BreakType < breaks[j].BreakType
	})

	status := StatusClean
	if len(breaks) > 0 || !pos.InvariantsOK {
		status = StatusBreaksFound
	}

	run := Run{
		ID:                      runID,
		StartedAt:               startedAt,
		CompletedAt:             completedAt,
		Status:                  status,
		LedgerSettledCount:      ledgerSettledCount,
		LedgerSettledMinor:      ledgerSettledMinor,
		BankSettledCount:        len(stmt.Entries),
		BankSettledMinor:        bankSettledMinor,
		BreakCount:              len(breaks),
		InvariantsOK:            pos.InvariantsOK,
		LiquidityAvailableMinor: pos.CustomerAvailableMinor,
		LiquidityHeldMinor:      pos.CustomerHeldMinor,
		ActiveHoldsCount:        pos.ActiveHoldsCount,
	}
	return run, breaks
}

func queryLiquidityTx(ctx context.Context, tx pgx.Tx, now time.Time) (LiquidityPosition, error) {
	pos := LiquidityPosition{CheckedAt: now}
	if err := tx.QueryRow(ctx, `
		SELECT
			(SELECT COALESCE(SUM(CASE WHEN a.kind = 'customer' THEN h.available_minor ELSE 0 END), 0)
			   FROM accounts a JOIN account_heads h ON h.account_id = a.id),
			(SELECT COALESCE(SUM(CASE WHEN a.kind = 'customer' THEN h.held_minor ELSE 0 END), 0)
			   FROM accounts a JOIN account_heads h ON h.account_id = a.id),
			(SELECT COALESCE(SUM(CASE WHEN a.kind = 'settlement' THEN h.available_minor + h.held_minor ELSE 0 END), 0)
			   FROM accounts a JOIN account_heads h ON h.account_id = a.id),
			(SELECT COUNT(*) FROM holds WHERE status = 'active'),
			(SELECT COALESCE(SUM(amount_minor), 0) FROM holds WHERE status = 'active'),
			(SELECT COUNT(*) FROM payments WHERE status = 'uncertain')
	`).Scan(
		&pos.CustomerAvailableMinor,
		&pos.CustomerHeldMinor,
		&pos.SettlementNetMinor,
		&pos.ActiveHoldsCount,
		&pos.ActiveHoldsMinor,
		&pos.UncertainPaymentsCount,
	); err != nil {
		return LiquidityPosition{}, fmt.Errorf("recon: query 24/7 liquidity: %w", err)
	}
	return pos, nil
}

func queryPaymentsTx(ctx context.Context, tx pgx.Tx) ([]ledgerPayment, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, uetr, end_to_end_id, amount_minor, status::text
		  FROM payments
	`)
	if err != nil {
		return nil, fmt.Errorf("recon: query payments: %w", err)
	}
	defer rows.Close()

	out := make([]ledgerPayment, 0)
	for rows.Next() {
		var p ledgerPayment
		if err := rows.Scan(&p.ID, &p.UETR, &p.EndToEndID, &p.AmountMinor, &p.Status); err != nil {
			return nil, fmt.Errorf("recon: scan payment: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (e *Engine) persistRun(ctx context.Context, run Run, breaks []Break) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("recon: begin persist tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO reconciliation_runs (
			id, started_at, completed_at, status,
			ledger_settled_count, ledger_settled_minor,
			bank_settled_count, bank_settled_minor,
			break_count, invariants_ok,
			liquidity_available_minor, liquidity_held_minor, active_holds_count, error_message
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`, run.ID, run.StartedAt, run.CompletedAt, run.Status,
		run.LedgerSettledCount, run.LedgerSettledMinor,
		run.BankSettledCount, run.BankSettledMinor,
		run.BreakCount, run.InvariantsOK,
		run.LiquidityAvailableMinor, run.LiquidityHeldMinor, run.ActiveHoldsCount, run.ErrorMessage); err != nil {
		return fmt.Errorf("recon: insert run: %w", err)
	}

	if len(breaks) > 0 {
		var batch pgx.Batch
		for _, b := range breaks {
			rawDetails, _ := json.Marshal(b.Details)
			if len(rawDetails) == 0 || string(rawDetails) == "null" {
				rawDetails = []byte("{}")
			}
			batch.Queue(`
				INSERT INTO reconciliation_breaks (
					id, run_id, uetr, end_to_end_id, break_type,
					ledger_amount_minor, bank_amount_minor, ledger_status, details, created_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			`, b.ID, b.RunID, b.UETR, b.EndToEndID, b.BreakType,
				b.LedgerAmountMinor, b.BankAmountMinor, b.LedgerStatus, rawDetails, b.CreatedAt)
		}
		br := tx.SendBatch(ctx, &batch)
		for range breaks {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return fmt.Errorf("recon: insert break: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("recon: close breaks batch: %w", err)
		}
	}

	return tx.Commit(ctx)
}

func (e *Engine) listRecentRuns(ctx context.Context, limit int) ([]Run, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id, started_at, completed_at, status,
		       ledger_settled_count, ledger_settled_minor,
		       bank_settled_count, bank_settled_minor,
		       break_count, invariants_ok,
		       liquidity_available_minor, liquidity_held_minor, active_holds_count, error_message
		  FROM reconciliation_runs
		 ORDER BY completed_at DESC, id DESC
		 LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("recon: list runs: %w", err)
	}
	defer rows.Close()

	out := make([]Run, 0)
	for rows.Next() {
		var r Run
		if err := rows.Scan(
			&r.ID, &r.StartedAt, &r.CompletedAt, &r.Status,
			&r.LedgerSettledCount, &r.LedgerSettledMinor,
			&r.BankSettledCount, &r.BankSettledMinor,
			&r.BreakCount, &r.InvariantsOK,
			&r.LiquidityAvailableMinor, &r.LiquidityHeldMinor, &r.ActiveHoldsCount, &r.ErrorMessage,
		); err != nil {
			return nil, fmt.Errorf("recon: scan run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (e *Engine) listBreaksForRun(ctx context.Context, runID uuid.UUID) ([]Break, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id, run_id, uetr, end_to_end_id, break_type,
		       ledger_amount_minor, bank_amount_minor, ledger_status, details, created_at
		  FROM reconciliation_breaks
		 WHERE run_id = $1
		 ORDER BY uetr, break_type
	`, runID)
	if err != nil {
		return nil, fmt.Errorf("recon: list breaks: %w", err)
	}
	defer rows.Close()

	out := make([]Break, 0)
	for rows.Next() {
		var b Break
		var rawDetails []byte
		if err := rows.Scan(
			&b.ID, &b.RunID, &b.UETR, &b.EndToEndID, &b.BreakType,
			&b.LedgerAmountMinor, &b.BankAmountMinor, &b.LedgerStatus, &rawDetails, &b.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("recon: scan break: %w", err)
		}
		if len(rawDetails) > 0 {
			_ = json.Unmarshal(rawDetails, &b.Details)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
