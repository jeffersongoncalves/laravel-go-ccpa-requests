package ccparequests_test

import (
	"context"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/schema"

	"github.com/jeffersongoncalves/laravel-go-ccpa-requests"
	"github.com/jeffersongoncalves/laravel-go-privacy"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func newApp(t *testing.T, env map[string]string) (*laraveltest.Client, context.Context, *ccparequests.Package) {
	t.Helper()
	env["APP_KEY"] = "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	env["DATABASE_URL"] = "sqlite::memory:"
	client := laraveltest.New(t, laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{
			privacy.New(func(cfg *privacy.Config) {
				cfg.Models = []privacy.Model{
					{Name: "User", Table: "users", Fields: []privacy.Field{{Column: "email", Anonymize: privacy.Mask}}},
					{Name: "Order", Table: "orders", Fields: []privacy.Field{{Column: "address"}}},
				}
			}),
			ccparequests.New(func(cfg *ccparequests.Config) {
				cfg.Related = []ccparequests.Related{{Model: "Order", Column: "user_id"}}
			}),
		},
	}, laraveltest.Env(env), laraveltest.RefreshDatabase, laraveltest.FakeDisk())
	ctx := client.Context()
	return client, ctx, ccparequests.From(ctx)
}

func seed(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, err := range []error{
		schema.Create(ctx, "users", func(t *schema.Blueprint) { t.ID(); t.String("email").Nullable() }),
		schema.Create(ctx, "orders", func(t *schema.Blueprint) {
			t.ID()
			t.BigInteger("user_id")
			t.String("address").Nullable()
		}),
		db.Table("users").Insert(ctx, db.Values{"email": "ann@example.com"}),
		db.Table("orders").Insert(ctx, db.Values{"user_id": 1, "address": "1 Main St"}),
		db.Table("orders").Insert(ctx, db.Values{"user_id": 1, "address": "2 Oak Ave"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestKnowExportsAndDeleteErases(t *testing.T) {
	client, ctx, requests := newApp(t, map[string]string{})
	seed(t, ctx)
	ann := privacy.NewSubject("User", 1)

	data := must(requests.Export(ctx, ann))
	if data["User"][0]["email"] != "ann@example.com" || len(data["Order"]) != 2 {
		t.Fatalf("export = %v", data)
	}

	know := must(requests.Open(ctx, ccparequests.Know, nil, ccparequests.Requester{}))
	if requests.Fulfil(ctx, &know, "") == nil {
		t.Error("not verified yet")
	}
	if err := requests.Verify(ctx, &know, &ann); err != nil {
		t.Fatal(err)
	}
	if err := requests.Fulfil(ctx, &know, "Sent by email"); err != nil {
		t.Fatal(err)
	}
	if know.Status != ccparequests.Completed || know.ExportPath == nil || *know.ExportPath != "ccpa/requests/request-1.json" {
		t.Errorf("know = %+v", know)
	}
	file := must(client.Disk("local").Get(ctx, *know.ExportPath))
	if !strings.Contains(string(file), "2 Oak Ave") {
		t.Errorf("file = %s", file)
	}
	if requests.Fulfil(ctx, &know, "") == nil {
		t.Error("already closed")
	}

	deletion := must(requests.Open(ctx, ccparequests.Delete, &ann, ccparequests.Requester{}))
	if err := requests.Verify(ctx, &deletion, nil); err != nil {
		t.Fatal(err)
	}
	if err := requests.Fulfil(ctx, &deletion, ""); err != nil {
		t.Fatal(err)
	}
	data = must(requests.Export(ctx, ann))
	if data["User"][0]["email"] != "a**************" || data["Order"][0]["address"] != nil {
		t.Errorf("erased = %v", data)
	}
}

func TestCorrectionsByHandAndOverdueTracking(t *testing.T) {
	client, ctx, requests := newApp(t, map[string]string{
		"CCPA_REQUESTS_DEADLINE_DAYS":             "0",
		"CCPA_REQUESTS_ACKNOWLEDGE_BUSINESS_DAYS": "0",
	})
	correct := must(requests.Open(ctx, ccparequests.Correct, nil, ccparequests.Requester{
		Name: "Ann", Email: "ann@example.com", Details: "My address is wrong."}))
	if err := requests.Verify(ctx, &correct, &privacy.Subject{Kind: "User", ID: "1"}); err != nil {
		t.Fatal(err)
	}
	if requests.Fulfil(ctx, &correct, "") == nil {
		t.Error("answered by hand")
	}
	if n := len(must(ccparequests.AcknowledgementOverdue(ctx))); n != 0 {
		t.Errorf("acknowledgement overdue = %d: due at the end of today", n)
	}
	client.Travel(time.Minute)
	if n := len(must(ccparequests.Overdue(ctx))); n != 1 {
		t.Errorf("overdue = %d: deadline of 0 days", n)
	}
	client.Command("ccpa:requests-overdue").AssertSuccessful().AssertErrorOutputContains("1 overdue")
	if err := requests.Acknowledge(ctx, &correct); err != nil {
		t.Fatal(err)
	}
	if correct.AcknowledgedAt == nil || correct.IsAcknowledgementOverdue() {
		t.Errorf("acknowledged = %+v", correct)
	}
	if requests.Extend(ctx, &correct, "Complex") == nil {
		t.Error("past its deadline")
	}
	if err := requests.Complete(ctx, &correct, "Address corrected."); err != nil {
		t.Fatal(err)
	}
	if n := len(must(ccparequests.Overdue(ctx))); n != 0 {
		t.Errorf("overdue after complete = %d", n)
	}

	other := must(requests.Open(ctx, ccparequests.Delete, nil, ccparequests.Requester{}))
	if err := requests.Reject(ctx, &other, "Identity not verified"); err != nil {
		t.Fatal(err)
	}
	if other.Status != ccparequests.Rejected || requests.Complete(ctx, &other, "") == nil {
		t.Errorf("rejected = %+v", other)
	}
}

func TestFortyFiveDaysExtendedOnceAndTenBusinessDaysToAcknowledge(t *testing.T) {
	_, ctx, requests := newApp(t, map[string]string{})
	request := must(requests.Open(ctx, ccparequests.Know, nil, ccparequests.Requester{}))
	days := func(at time.Time) int { return int(at.Sub(request.CreatedAt).Round(12*time.Hour) / (24 * time.Hour)) }
	if d := days(request.DueAt); d != 45 {
		t.Errorf("due in %d days", d)
	}
	if ack := int(request.AcknowledgeDueAt.Sub(request.CreatedAt) / (24 * time.Hour)); ack < 12 || ack > 14 {
		t.Errorf("10 weekdays, got %d days", ack)
	}
	if err := requests.Extend(ctx, &request, "Reasonably necessary"); err != nil {
		t.Fatal(err)
	}
	if d := days(request.DueAt); d != 90 || request.ExtensionReason == nil {
		t.Errorf("extended to %d days", d)
	}
	if requests.Extend(ctx, &request, "Again") == nil {
		t.Error("only once")
	}
	if n := len(must(ccparequests.Overdue(ctx))); n != 0 {
		t.Errorf("overdue = %d", n)
	}
}
