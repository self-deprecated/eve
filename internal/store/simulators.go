package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Simulator records exact ownership, an explicit job lease and one pending shutdown.
// Zero ReleasedAt is a lease, not an age-based expiry. Settled devices are never shut down
// again: a later boot may belong to another workflow or a person. A settled device that is
// still stopped and unbooted since SettledAt may be deleted once; DeletedAt records that.
//
// A warm device (Warm set) is instead shared by checks on one device type and runtime: it stays
// booted between them, JobID is the latest check to use it, and it has no job lease to release.
// Retiring it clears Warm and releases it, after which it follows the lifecycle above.
type Simulator struct {
	UDID            string    `json:"udid"`
	Name            string    `json:"name"`
	JobID           string    `json:"jobId"`
	ReleasedAt      time.Time `json:"releasedAt"`
	Settled         bool      `json:"settled"`
	SettledAt       time.Time `json:"settledAt"`
	DeletedAt       time.Time `json:"deletedAt"`
	LegacyProtected bool      `json:"legacyProtected,omitempty"` // old indefinite pins need explicit conversion
	LeaseUntil      time.Time `json:"leaseUntil"`
	LastAttemptAt   time.Time `json:"lastAttemptAt"`
	LastError       string    `json:"lastError,omitempty"`
	Warm            string    `json:"warm,omitempty"` // "<device type> <runtime>"
	Uses            int       `json:"uses,omitempty"`
	UsedAt          time.Time `json:"usedAt"`
	Kind            string    `json:"kind,omitempty"` // Warm, kept after the device retires
	// PreparedAt is when the server began to boot a warm device ahead of the next check; zero
	// once a check has it. Until then nobody may have waited for that boot to end.
	PreparedAt time.Time `json:"preparedAt"`
}

func (s *Store) RegisterSimulator(ctx context.Context, id, name, job string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO simulators (udid,name,job_id) VALUES (?,?,?)`, id, name, job)
	return err
}

// RegisterWarmSimulator records a new warm device for its first check, before it boots.
func (s *Store) RegisterWarmSimulator(ctx context.Context, id, name, job, warm string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO simulators (udid,name,job_id,warm,kind,uses,used_at) VALUES (?,?,?,?,?,1,?)`, id, name, job, warm, warm, ms(at))
	return err
}

// RegisterPreparedSimulator records a new warm device no check has used yet, before it boots.
// job is the last check that used a device of its kind.
func (s *Store) RegisterPreparedSimulator(ctx context.Context, id, name, job, warm string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO simulators (udid,name,job_id,warm,kind,prepared_at) VALUES (?,?,?,?,?,?)`, id, name, job, warm, warm, ms(at))
	return err
}

// SetSimulatorPrepared records that a warm device is being booted ahead of the next check, or,
// with a zero time, that it no longer is.
func (s *Store) SetSimulatorPrepared(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE simulators SET prepared_at=? WHERE udid=? AND warm<>''`, ms(at), id)
	return err
}

// UseWarmSimulator hands a warm device to the next check, and reports whether it got it: not if
// the device was retired meanwhile. Only warm devices are handed out and only retired ones are
// shut down or deleted, so each device goes one way or the other, whatever runs at once.
func (s *Store) UseWarmSimulator(ctx context.Context, id, job string, at time.Time) (bool, error) {
	return changed(s.db.ExecContext(ctx, `UPDATE simulators SET job_id=?,uses=uses+1,used_at=?,prepared_at=0 WHERE udid=? AND warm<>''`, job, ms(at), id))
}

// RetireWarmSimulator stops sharing a warm device and releases it for shutdown and deletion, on
// behalf of job (empty for the sweep). It reports false, changing nothing, while another
// unfinished job has the device.
func (s *Store) RetireWarmSimulator(ctx context.Context, id, job string, at time.Time) (bool, error) {
	return changed(s.db.ExecContext(ctx, `UPDATE simulators SET warm='',released_at=? WHERE udid=? AND warm<>''
		AND (job_id=? OR job_id IN (SELECT id FROM jobs WHERE jobs.id=simulators.job_id AND state IN (`+terminalList+`)))`, ms(at), id, job))
}

func changed(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

func (s *Store) Simulators(ctx context.Context) ([]Simulator, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT udid,name,job_id,released_at,settled,settled_at,deleted_at,protected,lease_until,last_attempt_at,last_error,warm,uses,used_at,kind,prepared_at FROM simulators ORDER BY last_attempt_at,udid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Simulator{}
	for rows.Next() {
		var d Simulator
		var released, settledAt, deletedAt, attempted, until, used, prepared int64
		if err := rows.Scan(&d.UDID, &d.Name, &d.JobID, &released, &d.Settled, &settledAt, &deletedAt, &d.LegacyProtected, &until, &attempted, &d.LastError, &d.Warm, &d.Uses, &used, &d.Kind, &prepared); err != nil {
			return nil, err
		}
		d.ReleasedAt = fromMS(released)
		d.SettledAt = fromMS(settledAt)
		d.DeletedAt = fromMS(deletedAt)
		d.LastAttemptAt = fromMS(attempted)
		d.LeaseUntil = fromMS(until)
		d.UsedAt = fromMS(used)
		d.PreparedAt = fromMS(prepared)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ReleaseSimulator records activity once, when the job actually stops using the device.
func (s *Store) ReleaseSimulator(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE simulators SET released_at=? WHERE udid=? AND released_at=0 AND settled=0`, ms(at), id)
	return err
}

// SimulatorCleanup records a shutdown attempt. The first success also sets settled_at, the
// start of the deletion grace period.
func (s *Store) SimulatorCleanup(ctx context.Context, id string, settled bool, detail string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE simulators SET settled=?,last_error=?,last_attempt_at=?,
		settled_at=CASE WHEN ? AND settled_at=0 THEN ? ELSE settled_at END WHERE udid=?`,
		settled, detail, ms(at), settled, ms(at), id)
	return err
}

// RepairSettledAt gives settled records without settled_at their grace-period start. A server
// older than settled_at keeps settling devices without it once a newer binary sharing eve.db
// (the fast-lane CLI on the build Mac) has run the migration, and the sweep never deletes a
// record with no settle time. As in the migration, the last attempt was the successful
// shutdown: nothing else writes last_attempt_at to a settled record until its settle time is
// known, so this must run before any deletion attempt.
func (s *Store) RepairSettledAt(ctx context.Context) (int64, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE simulators SET settled_at=last_attempt_at
		WHERE settled=1 AND settled_at=0 AND deleted_at=0 AND last_attempt_at>0`)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// SimulatorDeletion records a deletion attempt on a settled device: deleted (or already gone)
// ends its lifecycle; otherwise detail says why it was kept. Unchanged details are not rewritten.
func (s *Store) SimulatorDeletion(ctx context.Context, id string, deleted bool, detail string, at time.Time) error {
	if deleted {
		_, err := s.db.ExecContext(ctx, `UPDATE simulators SET deleted_at=?,last_error='',last_attempt_at=? WHERE udid=? AND deleted_at=0`, ms(at), ms(at), id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE simulators SET last_error=?,last_attempt_at=? WHERE udid=? AND deleted_at=0 AND last_error<>?`, detail, ms(at), id, detail)
	return err
}

var ErrSimulatorSettled = errors.New("Simulator cleanup already settled; only devices awaiting Eve cleanup can be leased")

// RenewSimulator converts legacy pins explicitly and never rearms settled cleanup. A borrowed
// device no longer counts as prepared: the next check must reset it.
func (s *Store) RenewSimulator(ctx context.Context, id string, until time.Time) error {
	r, err := s.db.ExecContext(ctx, `UPDATE simulators SET protected=0,lease_until=?,prepared_at=0 WHERE udid=? AND settled=0`, ms(until), id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var settled bool
	if err := s.db.QueryRowContext(ctx, `SELECT settled FROM simulators WHERE udid=?`, id).Scan(&settled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return ErrSimulatorSettled
}

// ReleaseSimulatorLease ends borrowing, without expiring the independent job lease or
// changing its idle timestamp. Already-idle devices can become eligible on the next sweep.
func (s *Store) ReleaseSimulatorLease(ctx context.Context, id string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE simulators SET protected=0,lease_until=0 WHERE udid=?`, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
