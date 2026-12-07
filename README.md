![Laravel Go CCPA Requests](banners/laravel-go-ccpa-requests.png)

# Laravel Go CCPA Requests

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-ccpa-requests?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-ccpa-requests/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-ccpa-requests/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-ccpa-requests/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-ccpa-requests?style=flat-square)](LICENSE.md)

CCPA/CPRA verifiable consumer requests (Cal. Civ. Code §§1798.105, 1798.106, 1798.110 and 1798.115) for [Laravel for Go](https://go.laravel.com): open a request, acknowledge it within 10 business days (CCPA Regulations §7021), verify the requester, fulfil the right to know (a JSON export on a disk) or to delete (the erasure of [laravel-go-privacy](https://github.com/jeffersongoncalves/laravel-go-privacy)) on its own, answer corrections by hand, track the 45-day deadline and its one 45-day extension (§1798.130(a)(2)(A)) and list overdue requests (`ccpa:requests-overdue`).

Go port of [jeffersongoncalves/laravel-ccpa-requests](https://github.com/jeffersongoncalves/laravel-ccpa-requests).

> Laravel for Go is in beta (0.x). This module follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-ccpa-requests
```

```go
import (
	"github.com/jeffersongoncalves/laravel-go-ccpa"
	"github.com/jeffersongoncalves/laravel-go-ccpa-requests"
	"github.com/jeffersongoncalves/laravel-go-privacy"
)

laravel.Options{
	Packages: []laravel.Package{
		ccpa.New(func(cfg *privacy.Config) {
			cfg.Models = []privacy.Model{
				{Name: "User", Table: "users", Fields: []privacy.Field{{Column: "email", Anonymize: privacy.Mask}}},
				{Name: "Order", Table: "orders", Fields: []privacy.Field{{Column: "address"}}},
			}
		}),
		ccparequests.New(func(cfg *ccparequests.Config) {
			// orders.user_id points at the consumer: their orders are theirs too
			cfg.Related = []ccparequests.Related{{Model: "Order", Column: "user_id"}}
		}),
	},
}
```

| Env | Default | |
|---|---|---|
| `CCPA_REQUESTS_DEADLINE_DAYS` | `45` | Days to answer (§1798.130(a)(2)(A)) |
| `CCPA_REQUESTS_EXTENSION_DAYS` | `45` | The one-time extension |
| `CCPA_REQUESTS_ACKNOWLEDGE_BUSINESS_DAYS` | `10` | Business days to confirm receipt (Regulations §7021) |
| `CCPA_REQUESTS_DISK` | default disk | Disk of the exports (keep it private) |
| `CCPA_REQUESTS_DIRECTORY` | `ccpa/requests` | Directory of the exports |

The `ccpa_consumer_requests` migration is registered by the package.

## Usage

```go
requests := ccparequests.From(r)
ann := privacy.NewSubject("User", user.ID)

req, err := requests.Open(r, ccparequests.Know, nil, ccparequests.Requester{Email: "ann@example.com"})
requests.Acknowledge(r, &req)                   // receipt confirmed (10 business days)
requests.Verify(r, &req, &ann)                  // identity checked, consumer attached
requests.Fulfil(r, &req, "Sent by email")       // export to ccpa/requests/request-1.json, completed

requests.Fulfil(r, &deletion, "")               // delete: erase every record (Keep columns stay)
requests.Extend(r, &other, "Reasonably necessary") // +45 days, once, before the deadline
requests.Complete(r, &correction, "Address corrected.") // corrections are answered by hand
requests.Reject(r, &unverified, "Identity not verified")

requests.Export(r, ann)                         // {"User": [{..}], "Order": [{..}, {..}]}
ccparequests.Overdue(r)                         // open requests past their deadline
ccparequests.AcknowledgementOverdue(r)          // open requests not acknowledged in time
```

```bash
your-app ccpa:requests-overdue
```

Every function returns an `error` (closed, unverified or by-hand request, no consumer, already extended, unknown model, query and disk errors). Opt-outs need no verification: see [laravel-go-ccpa-opt-out](https://github.com/jeffersongoncalves/laravel-go-ccpa-opt-out). Differences from the PHP package: no notifications or events (check `Overdue` from your own schedule), periods are whole days, and a consumer's records are its own privacy model plus `Related` ones.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
