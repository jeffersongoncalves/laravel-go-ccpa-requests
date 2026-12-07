// Package ccparequests is CCPA/CPRA verifiable consumer requests (Cal. Civ. Code §§1798.105,
// 1798.106, 1798.110 and 1798.115) for Laravel for Go: open a request, acknowledge it within 10
// business days (CCPA Regulations §7021), verify the requester, fulfil the right to know (a JSON
// export on a disk) or to delete (the privacy engine's anonymization) on its own, answer
// corrections by hand, track the 45-day deadline and its one 45-day extension
// (§1798.130(a)(2)(A)) and list overdue requests (ccpa:requests-overdue). Opt-outs need no
// verification: see laravel-go-ccpa-opt-out.
package ccparequests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/schema"
	"go.laravel.com/storage"

	"github.com/jeffersongoncalves/laravel-go-privacy"
)

// RequestType is a consumer right handled as a verifiable request.
type RequestType string

const (
	Know    RequestType = "know"    // §§1798.110 and 1798.115: categories and specific pieces
	Delete  RequestType = "delete"  // §1798.105
	Correct RequestType = "correct" // §1798.106: correct inaccurate personal information
)

// IsAutomatic reports the types Fulfil handles on its own; corrections are answered by hand,
// then Complete.
func (t RequestType) IsAutomatic() bool { return t == Know || t == Delete }

// Statuses.
const (
	Pending   = "pending"
	Completed = "completed"
	Rejected  = "rejected"
)

// Request is a verifiable consumer request.
type Request struct {
	ID               int64
	SubjectType      *string
	SubjectID        *string
	RequesterName    *string
	RequesterEmail   *string
	Type             RequestType
	Status           string
	Details          *string
	Response         *string
	ExportPath       *string
	DueAt            time.Time
	AcknowledgeDueAt *time.Time
	AcknowledgedAt   *time.Time
	ExtendedAt       *time.Time
	ExtensionReason  *string
	VerifiedAt       *time.Time
	CompletedAt      *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func (Request) TableName() string { return "ccpa_consumer_requests" }

func (r Request) IsOpen() bool     { return r.Status == Pending }
func (r Request) IsVerified() bool { return r.VerifiedAt != nil }
func (r Request) IsOverdue() bool  { return r.IsOpen() && r.DueAt.Before(time.Now()) }

// IsAcknowledgementOverdue: open, not acknowledged, past the business days (Regulations §7021).
func (r Request) IsAcknowledgementOverdue() bool {
	return r.IsOpen() && r.AcknowledgedAt == nil && r.AcknowledgeDueAt != nil && r.AcknowledgeDueAt.Before(time.Now())
}

// Subject is the consumer, once known.
func (r Request) Subject() (privacy.Subject, bool) {
	if r.SubjectType == nil || r.SubjectID == nil {
		return privacy.Subject{}, false
	}
	return privacy.Subject{Kind: *r.SubjectType, ID: *r.SubjectID}, true
}

// Requester is who asks, when not (yet) a known user.
type Requester struct{ Name, Email, Details string }

// Related says that rows of the privacy model Model whose Column holds the subject's id belong
// to the consumer too. Key is the model's key column (default id).
type Related struct{ Model, Column, Key string }

// Config is from CCPA_REQUESTS_*.
type Config struct {
	// DeadlineDays: CCPA_REQUESTS_DEADLINE_DAYS, default 45 (§1798.130(a)(2)(A)).
	DeadlineDays int
	// ExtensionDays: CCPA_REQUESTS_EXTENSION_DAYS, default 45: the one-time extension.
	ExtensionDays int
	// AcknowledgeBusinessDays: CCPA_REQUESTS_ACKNOWLEDGE_BUSINESS_DAYS, default 10 (Regulations §7021(a)).
	AcknowledgeBusinessDays int
	// Disk: CCPA_REQUESTS_DISK (the default disk when empty); Directory: CCPA_REQUESTS_DIRECTORY
	// (ccpa/requests). Keep it private: the file holds the consumer's personal information.
	Disk, Directory string
	Related         []Related
}

// DefaultConfig is the statutory defaults.
func DefaultConfig() Config {
	return Config{DeadlineDays: 45, ExtensionDays: 45, AcknowledgeBusinessDays: 10, Directory: "ccpa/requests"}
}

// Package registers the ccpa_consumer_requests migration and ccpa:requests-overdue.
type Package struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. configure runs after the env vars.
func New(configure ...func(cfg *Config)) *Package {
	p := &Package{configure: configure, config: DefaultConfig()}
	for _, c := range configure {
		c(&p.config)
	}
	return p
}

// Register reads CCPA_REQUESTS_*, adds the migration, the command and the service.
func (p *Package) Register(app *laravel.Registrar) error {
	env, def := app.Env(), DefaultConfig()
	cfg := Config{
		DeadlineDays:            env.Int("CCPA_REQUESTS_DEADLINE_DAYS", def.DeadlineDays),
		ExtensionDays:           env.Int("CCPA_REQUESTS_EXTENSION_DAYS", def.ExtensionDays),
		AcknowledgeBusinessDays: env.Int("CCPA_REQUESTS_ACKNOWLEDGE_BUSINESS_DAYS", def.AcknowledgeBusinessDays),
		Disk:                    env.String("CCPA_REQUESTS_DISK", ""),
		Directory:               env.String("CCPA_REQUESTS_DIRECTORY", def.Directory),
	}
	for _, c := range p.configure {
		c(&cfg)
	}
	p.config = cfg
	app.Services(p)
	app.Migrations(Migrations...)
	app.Commands(OverdueCommand{})
	return nil
}

// From resolves the registered service.
func From(ctx context.Context) *Package { return laravel.ServicesOf[*Package](ctx) }

// addBusinessDays is the end (UTC) of the days-th weekday after t.
func addBusinessDays(t time.Time, days int) time.Time {
	y, m, d := t.UTC().Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for days > 0 {
		day = day.AddDate(0, 0, 1)
		if day.Weekday() != time.Saturday && day.Weekday() != time.Sunday {
			days--
		}
	}
	return day.Add(24*time.Hour - time.Nanosecond)
}

// Open opens a request due in DeadlineDays, to acknowledge within AcknowledgeBusinessDays.
// subject may be nil.
func (p *Package) Open(ctx context.Context, kind RequestType, subject *privacy.Subject, requester Requester) (Request, error) {
	now := date.Now(ctx)
	ack := addBusinessDays(now, p.config.AcknowledgeBusinessDays)
	r := Request{Type: kind, Status: Pending, DueAt: now.AddDate(0, 0, p.config.DeadlineDays), AcknowledgeDueAt: &ack,
		RequesterName: opt(requester.Name), RequesterEmail: opt(requester.Email), Details: opt(requester.Details)}
	if subject != nil {
		r.SubjectType, r.SubjectID = &subject.Kind, &subject.ID
	}
	err := model.Create(ctx, &r)
	return r, err
}

// Acknowledge records that you confirmed receipt and explained how you will verify and answer
// (Regulations §7021).
func (p *Package) Acknowledge(ctx context.Context, r *Request) error {
	return model.Update(ctx, r, db.Values{"acknowledged_at": date.Now(ctx)})
}

// Verify marks the requester's identity as checked, attaching subject when not nil. Required
// before Fulfil: never export or erase on an unverified request.
func (p *Package) Verify(ctx context.Context, r *Request, subject *privacy.Subject) error {
	values := db.Values{"verified_at": date.Now(ctx)}
	if subject != nil {
		values["subject_type"], values["subject_id"] = subject.Kind, subject.ID
	}
	return model.Update(ctx, r, values)
}

// Extend pushes the deadline back once by ExtensionDays when reasonably necessary
// (§1798.130(a)(2)(A)). Tell the consumer, with reason, within the first 45 days. It fails for a
// closed, already extended or overdue request.
func (p *Package) Extend(ctx context.Context, r *Request, reason string) error {
	if !r.IsOpen() || r.ExtendedAt != nil {
		return fmt.Errorf("ccparequests: request [%d] is closed or was already extended", r.ID)
	}
	now := date.Now(ctx)
	if r.DueAt.Before(now) {
		return fmt.Errorf("ccparequests: request [%d] is past its deadline: extend it within the first 45 days", r.ID)
	}
	return model.Update(ctx, r, db.Values{"due_at": r.DueAt.AddDate(0, 0, p.config.ExtensionDays), "extended_at": now,
		"extension_reason": reason})
}

func closed(r *Request) error {
	if r.IsOpen() {
		return nil
	}
	return fmt.Errorf("ccparequests: request [%d] is already closed", r.ID)
}

// Fulfil handles an automatic request (know: export to a file; delete: erase), then completes
// it. It fails for a closed, unverified or by-hand request, or one without a consumer.
func (p *Package) Fulfil(ctx context.Context, r *Request, response string) error {
	if err := closed(r); err != nil {
		return err
	}
	if !r.IsVerified() {
		return fmt.Errorf("ccparequests: verify the requester's identity before fulfilling request [%d]", r.ID)
	}
	if !r.Type.IsAutomatic() {
		return fmt.Errorf("ccparequests: requests of type [%s] are answered by hand: call Complete when done", r.Type)
	}
	subject, ok := r.Subject()
	if !ok {
		return fmt.Errorf("ccparequests: request [%d] has no consumer: pass one to Verify", r.ID)
	}
	if r.Type == Know {
		path, err := p.ExportToFile(ctx, subject, fmt.Sprintf("request-%d.json", r.ID))
		if err != nil {
			return err
		}
		if err := model.Update(ctx, r, db.Values{"export_path": path}); err != nil {
			return err
		}
	} else if _, err := p.Erase(ctx, subject); err != nil {
		return err
	}
	return closeAs(ctx, r, Completed, response)
}

// Complete closes a request answered by hand.
func (p *Package) Complete(ctx context.Context, r *Request, response string) error {
	if err := closed(r); err != nil {
		return err
	}
	return closeAs(ctx, r, Completed, response)
}

// Reject refuses a request, with the reason (such as an unverifiable identity).
func (p *Package) Reject(ctx context.Context, r *Request, reason string) error {
	if err := closed(r); err != nil {
		return err
	}
	return closeAs(ctx, r, Rejected, reason)
}

func closeAs(ctx context.Context, r *Request, status, response string) error {
	return model.Update(ctx, r, db.Values{"status": status, "response": opt(response), "completed_at": date.Now(ctx)})
}

// Record is one record of a consumer: a privacy model name and its key.
type Record struct {
	Model string
	ID    any
}

// key is the id as the column most likely holds it: an integer when it parses as one.
func key(id string) any {
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		return n
	}
	return id
}

// Records lists every record of the consumer: its own row when its kind is a privacy model, plus
// the Related models' rows pointing at it.
func (p *Package) Records(ctx context.Context, subject privacy.Subject) ([]Record, error) {
	engine := privacy.From(ctx)
	var found []Record
	if _, err := engine.Export(ctx, subject.Kind, key(subject.ID)); err == nil {
		found = append(found, Record{subject.Kind, key(subject.ID)})
	} else if !errors.Is(err, privacy.ErrUnknownModel) && !db.IsNotFound(err) {
		return nil, err
	}
	tables := map[string]string{}
	for _, row := range engine.Inventory() {
		tables[row["model"]] = row["table"]
	}
	for _, rel := range p.config.Related {
		table, ok := tables[rel.Model]
		if !ok {
			return nil, fmt.Errorf("%w %q: declare it in privacy.Config.Models", privacy.ErrUnknownModel, rel.Model)
		}
		column := rel.Key
		if column == "" {
			column = "id"
		}
		ids, err := db.Table(table).Where(rel.Column, "=", key(subject.ID)).OrderBy(column).Pluck[any](ctx, column)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			found = append(found, Record{rel.Model, id})
		}
	}
	return found, nil
}

// Export returns the consumer's declared personal information (right to know, §1798.110),
// grouped by privacy model: {"User": [{..}], "Order": [..]}.
func (p *Package) Export(ctx context.Context, subject privacy.Subject) (map[string][]map[string]any, error) {
	records, err := p.Records(ctx, subject)
	if err != nil {
		return nil, err
	}
	data := map[string][]map[string]any{}
	for _, r := range records {
		row, err := privacy.From(ctx).Export(ctx, r.Model, r.ID)
		if err != nil {
			return nil, err
		}
		data[r.Model] = append(data[r.Model], row)
	}
	return data, nil
}

// ExportToFile writes Export as indented JSON at <Directory>/<filename> on the configured disk
// and returns the path.
func (p *Package) ExportToFile(ctx context.Context, subject privacy.Subject, filename string) (string, error) {
	data, err := p.Export(ctx, subject)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", err
	}
	path := strings.Trim(p.config.Directory, "/") + "/" + filename
	disk := storage.From(ctx)
	if p.config.Disk != "" {
		disk = disk.Disk(p.config.Disk)
	}
	return path, disk.Put(ctx, path, b)
}

// Erase anonymizes every record of the consumer (each field's strategy; Keep columns stay for
// the §1798.105(d) exceptions; tombstoned and audited by the engine) and returns how many records.
func (p *Package) Erase(ctx context.Context, subject privacy.Subject) (int, error) {
	records, err := p.Records(ctx, subject)
	if err != nil {
		return 0, err
	}
	for _, r := range records {
		if _, err := privacy.From(ctx).Anonymize(ctx, r.Model, r.ID); err != nil {
			return 0, err
		}
	}
	return len(records), nil
}

// Overdue returns the open requests past their deadline, oldest first.
func Overdue(ctx context.Context) ([]Request, error) {
	return model.Query[Request]().WhereEq("status", Pending).Where("due_at", "<", date.Now(ctx)).OrderBy("due_at").Get(ctx)
}

// AcknowledgementOverdue returns the open requests not acknowledged within the business days
// (Regulations §7021), oldest first.
func AcknowledgementOverdue(ctx context.Context) ([]Request, error) {
	return model.Query[Request]().WhereEq("status", Pending).WhereNull("acknowledged_at").
		Where("acknowledge_due_at", "<", date.Now(ctx)).OrderBy("id").Get(ctx)
}

// OverdueCommand is ccpa:requests-overdue: the open requests past their deadline, and those not
// acknowledged.
type OverdueCommand struct{}

func (OverdueCommand) Name() string        { return "ccpa:requests-overdue" }
func (OverdueCommand) Description() string { return "List overdue CCPA consumer requests" }
func (OverdueCommand) Run(ctx context.Context, out *console.Console) error {
	unacknowledged, err := AcknowledgementOverdue(ctx)
	if err != nil {
		return err
	}
	if len(unacknowledged) > 0 {
		out.Warnf("%d request(s) not acknowledged in time.", len(unacknowledged))
	}
	requests, err := Overdue(ctx)
	if err != nil {
		return err
	}
	if len(requests) == 0 {
		out.Info("No overdue consumer requests.")
		return nil
	}
	for _, r := range requests {
		out.Line(fmt.Sprintf("#%d %s due %s", r.ID, r.Type, r.DueAt.Format(time.DateTime)))
	}
	out.Warnf("%d overdue consumer request(s).", len(requests))
	return nil
}

// Migrations creates ccpa_consumer_requests; Register adds it.
var Migrations = []db.Migration{{Name: "2026_12_07_000000_create_ccpa_consumer_requests_table", Run: func(ctx context.Context) error {
	return schema.Create(ctx, "ccpa_consumer_requests", func(t *schema.Blueprint) {
		t.ID()
		// String keys: subjects may use int, UUID or ULID keys. Null until the requester is identified.
		t.String("subject_type").Nullable()
		t.String("subject_id").Nullable()
		t.String("requester_name").Nullable()
		t.String("requester_email").Nullable()
		t.String("type").Length(30)
		t.String("status").Length(20).Index()
		t.Text("details").Nullable()
		t.Text("response").Nullable()
		t.String("export_path").Nullable()
		t.Timestamp("due_at").Index()
		t.Timestamp("acknowledge_due_at").Nullable()
		t.Timestamp("acknowledged_at").Nullable()
		t.Timestamp("extended_at").Nullable()
		t.Text("extension_reason").Nullable()
		t.Timestamp("verified_at").Nullable()
		t.Timestamp("completed_at").Nullable()
		t.Timestamps()
		t.Index("subject_type", "subject_id")
	})
}}}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
