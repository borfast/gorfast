# The email worker, invitations and the sweep

Complete code for sending email with the retry rules in SKILL.md. Built and
tested against River v0.51.2 on Postgres and SQLite.

- [The email table](#the-email-table)
- [Args, worker and retry rules](#args-worker-and-retry-rules)
- [The recipients store](#the-recipients-store)
- [Invitations](#invitations)
- [The sweep](#the-sweep)

## The email table

Each email is one row in `email_recipients`, with its address, subject, body
and a status: `queued`, `sent` or `failed`. The job's args hold only the row's
ID. The app shows `status` and `failure_reason` to the people who need them, so
a failed email is visible without reading logs.

The tests create the tables from the Bun models with `NewCreateTable`. A real
app creates them in its own migration: `id` and `recipient_id` are `UUID` on
Postgres and a 16-byte `BLOB` with a `CHECK` on SQLite, as the README's
`bunstore.ID` section says. Create a recipient row with status `queued`, in the
same transaction as the job (see `references/enqueue.md`).

## Args, worker and retry rules

`deliver` holds the send, retry and failure logic once, and every email worker
calls it. Its `switch` is the retry table in SKILL.md.

`internal/jobs/email.go`:

```go
package jobs

import (
	"context"
	"database/sql"
	"errors"
	"net/textproto"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// SendEmailArgs holds only the recipient's ID. River keeps args as plain JSON,
// so the address, subject and text stay in the app's tables.
type SendEmailArgs struct {
	RecipientID uuid.UUID
}

func (SendEmailArgs) Kind() string { return "send_email" }

// InsertOpts allows 12 tries: the last is about 11 hours after the first.
// An email later than that is no use, and River's default of 25 tries takes 3 weeks.
func (SendEmailArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 12}
}

// Message is one email, ready to send.
type Message struct{ To, Subject, Text string }

// Sender sends an email, for example through net/smtp.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// IsPermanent reports whether err rejects the recipient (SMTP 550, 551, 553). Other
// 5xx replies, such as 535 for a wrong password, come from the app's setup and are retried.
func IsPermanent(err error) bool {
	var tpErr *textproto.Error
	if !errors.As(err, &tpErr) {
		return false
	}
	return tpErr.Code == 550 || tpErr.Code == 551 || tpErr.Code == 553
}

// Recipients reads and records the state of each email. MarkFailed changes only
// a recipient that is still queued, so calling it twice is safe.
type Recipients interface {
	// Load returns an error wrapping sql.ErrNoRows if the recipient does not exist.
	Load(ctx context.Context, id uuid.UUID) (m Message, sent bool, err error)
	MarkSent(ctx context.Context, id uuid.UUID) error
	MarkFailed(ctx context.Context, id uuid.UUID, reason string) error
}

// SendEmailWorker sends one email. River may run a job twice, so it skips an
// email already sent; a crash between Send and MarkSent can still send it twice.
type SendEmailWorker struct {
	river.WorkerDefaults[SendEmailArgs]
	Sender     Sender
	Recipients Recipients
}

func (w *SendEmailWorker) Work(ctx context.Context, job *river.Job[SendEmailArgs]) error {
	return deliver(ctx, job.JobRow, job.Args.RecipientID, w.Sender, w.Recipients)
}

// deliver sends one email and records the result. Every email worker calls it,
// so all kinds follow the same retry rules.
func deliver(ctx context.Context, job *rivertype.JobRow, id uuid.UUID, s Sender, r Recipients) error {
	m, sent, err := r.Load(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return river.JobCancel(err) // The row is gone, so no later try can send it.
	}
	if err != nil || sent {
		return err
	}
	err = s.Send(ctx, m)
	switch {
	case err == nil:
		return r.MarkSent(ctx, id)
	case ctx.Err() != nil:
		// Shutdown or timeout. River gives a stopped try back only if ctx's error is in err.
		return errors.Join(err, ctx.Err())
	case IsPermanent(err):
		if markErr := r.MarkFailed(ctx, id, err.Error()); markErr != nil {
			return markErr
		}
		return river.JobCancel(err)
	case job.Attempt >= job.MaxAttempts:
		// The last try: record the failure where the app can show it.
		return errors.Join(err, r.MarkFailed(ctx, id, err.Error()))
	default:
		return err
	}
}
```

`Sender` is the app's mail transport. A `Sender` built on `net/smtp` returns
the server's reply as a `*textproto.Error`, which `IsPermanent` reads. A
`Sender` for an HTTP email API must turn the API's "recipient rejected" reply
into an error that `IsPermanent` (or the app's own version) recognises; every
other error is retried.

If `Load` finds no row (the recipient was deleted after the job was added), no
later try can succeed, so `deliver` cancels the job at once. Bun's `Scan`
returns `sql.ErrNoRows`; any other `Recipients` must wrap it too, or the job is
retried 12 times for nothing.

When `ctx` ends during `Send`, `deliver` joins `ctx.Err()` to the `Sender`'s
error. On shutdown, River gives the try back only if the error holds the
context's error, and a `Sender` may return its own error, not `ctx.Err()`,
after ctx ends.

The failure reason stored in `failure_reason` is `err.Error()`. For a
`textproto.Error` that quotes the text: `550 "no such user"`.

The worker reads and writes through the `*bun.DB`, not a transaction held
across `Send`. On SQLite, with one connection, such a transaction would block
every other write for as long as the mail server takes.

## The recipients store

`MarkFailed` changes only a row that is still `queued`. That makes it safe to
call twice (from the worker and then the sweep), and it never marks a sent
email as failed unless `MarkSent` itself failed (see SKILL.md, "Cases to know").

`internal/jobs/recipients.go`:

```go
package jobs

import (
	"context"
	"uuid"

	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/auth/bunstore"
)

// Recipient is one email to send. Status is "queued", "sent" or "failed".
type Recipient struct {
	bun.BaseModel `bun:"table:email_recipients"`

	ID            bunstore.ID `bun:"id,pk,type:uuid"`
	Email         string      `bun:"email,notnull"`
	Subject       string      `bun:"subject,notnull"`
	Body          string      `bun:"body,notnull"`
	Status        string      `bun:"status,notnull"`
	FailureReason string      `bun:"failure_reason,notnull"`
}

// RecipientStore is the Recipients for the email_recipients table.
type RecipientStore struct {
	DB bun.IDB
}

func (s RecipientStore) Load(ctx context.Context, id uuid.UUID) (Message, bool, error) {
	var r Recipient
	if err := s.DB.NewSelect().Model(&r).Where("id = ?", bunstore.ID(id)).Scan(ctx); err != nil {
		return Message{}, false, err
	}
	return Message{To: r.Email, Subject: r.Subject, Text: r.Body}, r.Status == "sent", nil
}

func (s RecipientStore) MarkSent(ctx context.Context, id uuid.UUID) error {
	_, err := s.DB.NewUpdate().Model((*Recipient)(nil)).
		Set("status = 'sent'").
		Where("id = ?", bunstore.ID(id)).
		Exec(ctx)
	return err
}

func (s RecipientStore) MarkFailed(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := s.DB.NewUpdate().Model((*Recipient)(nil)).
		Set("status = 'failed'").
		Set("failure_reason = ?", reason).
		Where("id = ?", bunstore.ID(id)).
		Where("status = 'queued'").
		Exec(ctx)
	return err
}
```

## Invitations

An invitation is an email with a link that holds a secret token. The token must
not be in the job's args (River keeps them as plain text) or in the database.
So `InvitationRecipients.Load` makes a new token on each try, stores only its
SHA-256 hash, and adds the link to the email. Only the newest link works.
`CheckInvitationToken` compares the hash in constant time.

Invitations have their own kind, `send_invitation`, because River allows one
worker per kind. `SendInvitationWorker` calls the same `deliver`, so the retry
rules are the same, and `SendInvitationArgs` takes `MaxAttempts` from
`SendEmailArgs`.

`internal/jobs/invitation.go`:

```go
package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/auth/bunstore"
)

// InvitationToken holds the hash of an invitation link's token, never the token.
type InvitationToken struct {
	bun.BaseModel `bun:"table:invitation_tokens"`

	RecipientID bunstore.ID `bun:"recipient_id,pk,type:uuid"`
	Hash        string      `bun:"hash,notnull"`
}

// SendInvitationArgs is its own kind: River allows one worker per kind. Like
// SendEmailArgs, it holds only the ID of a row in email_recipients.
type SendInvitationArgs struct {
	RecipientID uuid.UUID
}

func (SendInvitationArgs) Kind() string { return "send_invitation" }

func (SendInvitationArgs) InsertOpts() river.InsertOpts { return SendEmailArgs{}.InsertOpts() }

// SendInvitationWorker sends one invitation, with the same rules as SendEmailWorker.
type SendInvitationWorker struct {
	river.WorkerDefaults[SendInvitationArgs]
	Sender      Sender
	Invitations InvitationRecipients
}

func (w *SendInvitationWorker) Work(ctx context.Context, job *river.Job[SendInvitationArgs]) error {
	return deliver(ctx, job.JobRow, job.Args.RecipientID, w.Sender, w.Invitations)
}

// InvitationRecipients adds an invitation link to each email. Each try makes a
// new token and replaces the stored hash, so only the newest link works.
type InvitationRecipients struct {
	RecipientStore
	LinkBase string
}

func (r InvitationRecipients) Load(ctx context.Context, id uuid.UUID) (Message, bool, error) {
	m, sent, err := r.RecipientStore.Load(ctx, id)
	if err != nil || sent {
		return m, sent, err
	}
	token := rand.Text()
	t := &InvitationToken{RecipientID: bunstore.ID(id), Hash: hashToken(token)}
	_, err = r.DB.NewInsert().Model(t).
		On("CONFLICT (recipient_id) DO UPDATE").
		Set("hash = EXCLUDED.hash").
		Exec(ctx)
	if err != nil {
		return Message{}, false, err
	}
	m.Text += "\n\n" + r.LinkBase + token
	return m, false, nil
}

// CheckInvitationToken reports whether token is the newest one sent to the recipient.
func CheckInvitationToken(ctx context.Context, db bun.IDB, recipientID uuid.UUID, token string) (bool, error) {
	var t InvitationToken
	err := db.NewSelect().Model(&t).Where("recipient_id = ?", bunstore.ID(recipientID)).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare([]byte(hashToken(token)), []byte(t.Hash)) == 1, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
```

Left out on purpose, to keep the code short; a real app adds both:

- **An expiry.** Store a creation time with the hash and refuse old tokens in
  `CheckInvitationToken`.
- **Use once.** Delete the token row when the invitation is accepted.

## The sweep

The worker records a failure when it cancels and on the last try. The sweep
records the failures it never saw: a job River discarded because the app
crashed during its last try, or a last try that ran out of time. It lists every
`discarded` and `cancelled` job of both email kinds and calls `MarkFailed`.
River keeps discarded jobs for 7 days and the sweep runs every hour, so it sees
each job many times; `MarkFailed` makes the repeats do nothing.

`internal/jobs/sweep.go`:

```go
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// SweepArgs is the job that records email failures the worker never saw, such
// as a job River discarded because the app crashed during its last try.
type SweepArgs struct{}

func (SweepArgs) Kind() string { return "sweep_failed_email" }

// SweepWorker marks failed the recipient of every email job River gave up on.
// MarkFailed skips sent and already failed recipients, so running it again is safe.
type SweepWorker struct {
	river.WorkerDefaults[SweepArgs]
	Recipients Recipients
}

func (w *SweepWorker) Work(ctx context.Context, _ *river.Job[SweepArgs]) error {
	client, err := river.ClientFromContextSafely[*sql.Tx](ctx)
	if err != nil {
		return err
	}
	params := river.NewJobListParams().
		Kinds(SendEmailArgs{}.Kind(), SendInvitationArgs{}.Kind()).
		States(rivertype.JobStateDiscarded, rivertype.JobStateCancelled).
		First(100)
	for {
		res, err := client.JobList(ctx, params)
		if err != nil {
			return err
		}
		for _, job := range res.Jobs {
			var args struct{ RecipientID uuid.UUID } // Both kinds hold this field.
			if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
				return err
			}
			if err := w.Recipients.MarkFailed(ctx, args.RecipientID, failureReason(job)); err != nil {
				return err
			}
		}
		if len(res.Jobs) < 100 {
			return nil
		}
		params = params.After(res.LastCursor)
	}
}

// failureReason is the job's last error, or its state if it has none.
func failureReason(job *rivertype.JobRow) string {
	if len(job.Errors) == 0 {
		return "job " + string(job.State)
	}
	return job.Errors[len(job.Errors)-1].Error
}

// SweepJob runs the sweep every hour and once at start. River keeps discarded
// jobs for 7 days, so the sweep sees each one many times.
func SweepJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return SweepArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
```

When you add an email kind, add it to `Kinds(...)` in the sweep, and keep a
`RecipientID` field in its args, which the sweep decodes for every kind.

A "resend" feature must not queue a second job for the same recipient row:
the first job, still kept as `discarded`, would make the sweep mark the row
`failed` while the new job waits. Resend with a new recipient row, or delete
the old job first.

The sweep reads every kept job of these kinds each hour. That is fine for most
apps. An app with a very large number of failed emails can filter the list by
when the job finished.
