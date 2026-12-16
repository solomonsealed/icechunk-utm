package job

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/solomonsealed/icechunk-go/storage"
)

// A job's statuses, in its log record.
const (
	Queued   = "queued"   // accepted and sent to the queue
	Running  = "running"  // a delivery started it
	Retrying = "retrying" // a delivery failed in a way another may not
	Done     = "done"     // committed, or found already committed
	Failed   = "failed"   // can't run as written; not retried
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

// A Log keeps one record per job id, as <id>.json in its storage. Records
// are written without conditions: the service changes a job from one place
// at a time (the request that queues it, then its deliveries one by one,
// then the dead-letter consumer).
type Log struct {
	Storage storage.Writer
}

// Get returns a job's record, or nil if there is none.
func (l Log) Get(ctx context.Context, id string) (*Record, error) {
	b, err := l.Storage.Get(ctx, id+".json", nil)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Put writes a job's record.
func (l Log) Put(ctx context.Context, r *Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = l.Storage.Put(ctx, r.Job.ID+".json", b, nil)
	return err
}

// Delivery is one delivery of a job by the queue, from start to finish.
type Delivery struct {
	Log     Log
	Job     *Job
	Attempt int
	rec     *Record
}

// Start marks the job running, creating its record if the job was queued
// some other way than through the service.
func (d *Delivery) Start(ctx context.Context, now time.Time) error {
	r, err := d.Log.Get(ctx, d.Job.ID)
	if err != nil {
		return err
	}
	if r == nil {
		r = &Record{Job: d.Job, Queued: now}
	}
	r.Status, r.Attempts, r.Started, r.Finished = Running, d.Attempt, &now, nil
	d.rec = r
	return d.Log.Put(ctx, r)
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
