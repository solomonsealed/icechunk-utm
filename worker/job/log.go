package job

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/solomonsealed/icechunk-go/storage"
)

// A job's statuses, in its log record.
const (
	Queued   = "queued"   // recorded, and sent to the queue
	Running  = "running"  // a delivery started it
	Retrying = "retrying" // a delivery failed in a way another may not
	Done     = "done"     // committed, or found already committed
	Failed   = "failed"   // can't run as written, or refused by the queue; not retried
	Dead     = "dead"     // the queue gave up after its retries
)

// A Record is a job's entry in the job log.
type Record struct {
	Job      *Job       `json:"job"`
	Status   string     `json:"status"`
	Attempts int        `json:"attempts,omitempty"`
	Outcome  *Outcome   `json:"outcome,omitempty"`
	Error    string     `json:"error,omitempty"`
	Queued   time.Time  `json:"queued"`
	Started  *time.Time `json:"started,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
}

// A Log keeps one record per job id, as <id>.json in its storage. The
// deliveries of a job come one by one, then the dead-letter consumer, and they
// write its record without conditions. Submit can run at the same time as a
// delivery, so it only replaces the record that it knows.
type Log struct {
	Storage storage.Writer
}

// Get returns a job's record, or nil if there is none.
func (l Log) Get(ctx context.Context, id string) (*Record, error) {
	r, _, err := l.get(ctx, id)
	return r, err
}

// get is Get, with the record's version for a conditional write.
func (l Log) get(ctx context.Context, id string) (*Record, string, error) {
	b, version, err := l.Storage.GetVersion(ctx, id+".json")
	if errors.Is(err, storage.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, "", err
	}
	return &r, version, nil
}

// Put writes a job's record.
func (l Log) Put(ctx context.Context, r *Record) error {
	_, err := l.put(ctx, r, nil)
	return err
}

func (l Log) put(ctx context.Context, r *Record, opts *storage.PutOptions) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return l.Storage.Put(ctx, r.Job.ID+".json", b, opts)
}

// replace writes a job's record if the stored one still has the version, or
// if there still is none and the version is empty. It fails with
// storage.ErrPreconditionFailed otherwise.
func (l Log) replace(ctx context.Context, r *Record, version string) (string, error) {
	return l.put(ctx, r, &storage.PutOptions{IfMatch: version, IfNotExists: version == "",
		// Tells this write from another one if its answer is lost.
		Metadata: map[string]string{storage.WriteIDMetadataKey: rand.Text()}})
}

// Submit records a job as queued and calls send to put it in the queue. It
// returns the job's record, and false if the job wasn't sent because it is
// already queued, running or done.
//
// The record comes first, since the queue may deliver the job before send
// returns. If send fails, the record says that the job failed, and the job can
// be sent again like any other that failed. A request may also end between the
// two, which leaves a queued job without a message. Nobody can tell it from one
// that waits for its turn, so a queued job can be sent again as well. It must be
// the same job, because the first message may still arrive. Two messages do no
// harm: see Delivery.Start.
func (l Log) Submit(ctx context.Context, j *Job, now time.Time, send func() error) (r *Record, sent bool, err error) {
	old, version, err := l.get(ctx, j.ID)
	if err != nil {
		return nil, false, err
	}
	if old != nil && old.Status != Failed && old.Status != Dead && !(old.Status == Queued && same(old.Job, j)) {
		return old, false, nil
	}
	r = &Record{Job: j, Status: Queued, Queued: now}
	version, err = l.replace(ctx, r, version)
	if errors.Is(err, storage.ErrPreconditionFailed) {
		// Another request has sent the job, or a delivery has started it.
		r, err = l.Get(ctx, j.ID)
		return r, false, err
	}
	if err != nil {
		return nil, false, err
	}
	if err := send(); err != nil {
		r.Status, r.Error, r.Finished = Failed, err.Error(), &now
		_, logErr := l.replace(ctx, r, version)
		if errors.Is(logErr, storage.ErrPreconditionFailed) {
			logErr = nil // a delivery has started, so the queue did take the job
		}
		return nil, false, errors.Join(err, logErr)
	}
	return r, true, nil
}

func same(a, b *Job) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// Delivery is one delivery of a job by the queue, from start to finish.
type Delivery struct {
	Log     Log
	Job     *Job
	Attempt int
	rec     *Record
}

// Start marks the job running, creating its record if the job was queued
// some other way than through the service. It reports false if an earlier
// delivery has done the job, which must not run again then: the grid's history
// only tells if the job changed something.
func (d *Delivery) Start(ctx context.Context, now time.Time) (run bool, err error) {
	r, err := d.Log.Get(ctx, d.Job.ID)
	if err != nil {
		return false, err
	}
	if r == nil {
		r = &Record{Job: d.Job, Queued: now}
	}
	if r.Status == Done {
		return false, nil
	}
	r.Status, r.Attempts, r.Started, r.Finished = Running, d.Attempt, &now, nil
	d.rec = r
	return true, d.Log.Put(ctx, r)
}

// Finish records how the delivery ended: done with out, failed for good, or
// to be retried. It reports whether the queue should retry the job.
func (d *Delivery) Finish(ctx context.Context, now time.Time, out *Outcome, runErr error) (retry bool, err error) {
	r := d.rec
	switch {
	case runErr == nil:
		r.Status, r.Outcome, r.Error = Done, out, ""
	case Permanent(runErr):
		r.Status, r.Error = Failed, runErr.Error()
	default:
		r.Status, r.Error, retry = Retrying, runErr.Error(), true
	}
	if !retry {
		r.Finished = &now
	}
	return retry, d.Log.Put(ctx, r)
}

// Bury marks a job the queue gave up on, keeping the last error.
func (l Log) Bury(ctx context.Context, j *Job, attempts int, now time.Time) error {
	r, err := l.Get(ctx, j.ID)
	if err != nil {
		return err
	}
	if r == nil {
		r = &Record{Job: j, Queued: now}
	}
	if r.Status == Done {
		return nil // a later delivery got through after all
	}
	r.Status, r.Attempts, r.Finished = Dead, max(r.Attempts, attempts), &now
	return l.Put(ctx, r)
}
