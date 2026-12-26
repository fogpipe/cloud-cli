package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Project represents a Fogpipe project.
type Project struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organization_id"`
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Status         string `json:"status"` // active, suspended, deleting
	Namespace      string `json:"namespace"`
	Egress         string `json:"egress"`
	// CallerPermissions is every permission the caller holds on the project,
	// organization inheritance included, flattened from every role: what a
	// client draws its offers from, never from a refused request. Omitted when
	// the caller holds none.
	CallerPermissions []string  `json:"caller_permissions,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// CreateProjectRequest is the request body for creating a project.
type CreateProjectRequest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Egress      string `json:"egress,omitempty"`
}

// AuditEntry is one record from the audit log.
type AuditEntry struct {
	ID           string    `json:"id"`
	Timestamp    time.Time `json:"ts"`
	ActorType    string    `json:"actor_type"`
	Actor        string    `json:"actor"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resource_type"`
	ResourceID   string    `json:"resource_id"`
	// ResourceName is the resource's name now, read when the log is listed;
	// empty once it is gone or when its kind has no name of its own.
	ResourceName string         `json:"resource_name,omitempty"`
	Details      map[string]any `json:"details,omitempty"`
}

// CostReport is what an org, or one of its projects, cost over a window,
// grouped by up to one entity axis and one time axis (ADR-273).
//
// Amounts are decimal strings and are not rounded: the rows sum exactly to
// Total before its one rounding to the currency's minor unit. The invoice
// rounds per line and is the bill, so the two can differ by under a cent per
// invoice line. Parse only to format.
type CostReport struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// GroupBy is the grouping the rows are in: up to one of project, resource
	// and resource_type, and up to one of hour, day and month.
	GroupBy  []string `json:"group_by"`
	Currency string   `json:"currency"`
	// PriceBooks are the rate cards the window was priced under, each with the
	// part of the window it held. The same usage costs differently under a
	// different card, so a figure quoted without its book cannot be checked.
	PriceBooks []CostPriceBook `json:"price_books"`
	Rows       []CostRow       `json:"rows"`
	Total      string          `json:"total"`
	// MeteredThrough is the end of the newest hour metering has recorded: the
	// total holds nothing after it. A metered hour lands about 52 minutes
	// after it ends, so a total is that far behind the clock. Null before any
	// hour is recorded.
	MeteredThrough *time.Time `json:"metered_through"`
	// Unpriced is the usage in the window that no rate prices. It is in neither
	// Rows nor Total, and it is not free: its invoice waits for a rate (ADR-271).
	Unpriced []UnpricedCost `json:"unpriced"`
	// Credits and AmountDue are present when the window is whole months and
	// the read is the org's (ADR-276): one entry per month the org held a
	// credit in, and Total less every credit applied. Total keeps meaning
	// usage at the org's rates. Both are absent for a window not aligned to
	// months and for a project's cost.
	Credits   []CostCredit `json:"credits,omitempty"`
	AmountDue string       `json:"amount_due,omitempty"`
	// WrittenOff is what of Total less the credits is not owed: everything
	// above the credit for an organization that stops when its pool is used
	// up, which never owes. Present with AmountDue, absent when nothing is.
	WrittenOff string `json:"written_off,omitempty"`
}

// CostCredit is one month's credit in a cost window (ADR-276): the allowance
// the org held for the month, and what of it the month's priced usage in the
// window consumed, never more than the allowance.
type CostCredit struct {
	PeriodStart time.Time `json:"period_start"`
	// Kind is `monthly`, an amount a month, or `pool`, one total used once.
	// A monthly credit's allowance is its amount; a pool's is what was left
	// of it when the month began.
	Kind      string `json:"kind"`
	Allowance string `json:"allowance"`
	Applied   string `json:"applied"`
	// RunsOutAt is when the month's usage reaches the allowance at the
	// month's pace so far, for the month in progress only: a straight-line
	// estimate from what has been used since the month began, never a
	// promise. Absent until a day of the month has elapsed, when nothing has
	// been used, when the pace does not reach the allowance before the month
	// ends, and once the allowance is fully applied. A pool's may lie after
	// the month, and is absent past the pool's last month.
	RunsOutAt *time.Time `json:"runs_out_at,omitempty"`
}

// OrgCredit is the credit an organization holds for the month in progress
// as the organization reads it: what its invoices are taken down by and the
// months it covers. Granted by the platform operator; an organization reads
// it and sets it nowhere.
type OrgCredit struct {
	// Kind is `monthly`, where Amount is taken off each month's invoice and
	// an unused part lapses with its month, or `pool`, where Amount is one
	// total that months draw down until it is used up.
	Kind     string `json:"kind"`
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
	// Remaining is what is left of a pool now, the month in progress
	// counted; absent on a monthly credit. Low says less than a fifth of a
	// pool is left, none included.
	Remaining string `json:"remaining,omitempty"`
	Low       bool   `json:"low,omitempty"`
	// StopsAtZero says the organization runs on this pool alone: once it is
	// used up, the organization's apps, jobs, runners and websites stop and
	// its data is kept.
	StopsAtZero bool `json:"stops_at_zero,omitempty"`
	// EffectiveFrom is the first month covered; EffectiveTo the first month no
	// longer covered, absent while the credit is held with no end.
	EffectiveFrom time.Time  `json:"effective_from"`
	EffectiveTo   *time.Time `json:"effective_to,omitempty"`
}

// CostPriceBook is a rate card and the part of a cost window it priced.
type CostPriceBook struct {
	PriceBook string    `json:"price_book"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
}

// CostRow is one group of a CostReport. Only the keys of the grouping asked
// for are set.
type CostRow struct {
	// Set when grouped by project or by resource.
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	// ProjectDeleted and ResourceDeleted say the row's project, or its
	// resource, no longer exists. The record still prices what a deleted one
	// used, under the name it last had, and a live one may have taken that
	// name since; these are what tell the two apart.
	ProjectDeleted bool `json:"project_deleted,omitempty"`
	// Set when grouped by resource: the app, instance, job, runner or bucket
	// the usage was measured on, by its newest name. Empty for usage measured
	// on no resource of the project.
	ResourceID      string `json:"resource_id,omitempty"`
	ResourceName    string `json:"resource_name,omitempty"`
	ResourceDeleted bool   `json:"resource_deleted,omitempty"`
	// Kind is set when grouped by resource: what the usage was measured on.
	// app, instance, job, runner or bucket for a row naming that resource;
	// registry, backups or volume for what is measured on the project itself;
	// empty for usage measured on nothing it could be attributed to.
	Kind string `json:"kind,omitempty"`
	// Set when grouped by resource_type. One row per type and rate, so a window
	// spanning a price change shows each rate that applied rather than an
	// average nobody was charged. Quantities only add within one type.
	ResourceType string `json:"resource_type,omitempty"`
	Unit         string `json:"unit,omitempty"`
	UnitPrice    string `json:"unit_price,omitempty"`
	Quantity     string `json:"quantity,omitempty"`
	// PeriodStart is the hour, day or month the row covers, when grouped by one.
	PeriodStart *time.Time `json:"period_start,omitempty"`
	Amount      string     `json:"amount"`
}

// UnpricedCost is usage in a cost window that no rate prices.
type UnpricedCost struct {
	ResourceType string `json:"resource_type"`
	Unit         string `json:"unit"`
	Quantity     string `json:"quantity"`
}

// CapacityReport is what an organization, or one of its projects, holds
// against what it may hold, one axis at a time (ADR-279). An axis is one
// dimension in its own unit, and nothing in the report adds across axes: a
// GiB of memory and a GiB of disk are different resources at different prices.
// Money, the one total across resources, is the cost read's.
type CapacityReport struct {
	// Scope is "organization" or "project".
	Scope string    `json:"scope"`
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	// Step is the width of each point of an axis's Series: "hour" or "day".
	Step string         `json:"step"`
	Axes []CapacityAxis `json:"axes"`
}

// CapacityAxis is one dimension of a CapacityReport.
//
// Allowed is the organization's bound on this axis, at organization scope
// only. Counted is what the bound counts now, the number a create is refused
// by, and Counts says what that is: "booked", what may run at once (every app
// at its max scale, every runner at its max runners, every instance at its
// instances); "stored", what was last measured held; "written", the newest
// hour's log rate. At organization scope Counted is the organization's; at
// project scope it is the project's own part, on a booked axis only, since the
// organization's sums projects its members may not see. Reserved and Used are
// the scope's in the latest hour
// their source recorded, named by ReservedHour and UsedHour: what metering
// last billed on this axis and what was last measured. A metered hour lands
// about 52 minutes after it ends, so neither is the present.
//
// Reserved, Used and their hours are always present, as a value or as null,
// and null is "no reading", never zero (docs/reading-a-zero.md):
//
//   - Allowed is absent at project scope, and at organization scope when the
//     bound cannot be read; a malformed bound refuses every create on the axis.
//   - Counted is absent when its source was not read (no cluster, or a
//     measured axis that has never been measured), and at project scope on an
//     axis whose bound does not count what is booked.
//   - Counts is absent on an axis with no bound.
//   - OrgBound is present on an axis the organization bounds, at both scopes:
//     "at" once what the bound counts reaches it, so a create on the axis is
//     refused; "near" from 80% of it; "below" under that. Absent when that
//     cannot be read.
//   - Reserved is null on an axis where Reserves is false (nothing reserves it:
//     its use is what counts against the bound), and otherwise until metering
//     has recorded an hour the scope existed in.
//   - Used is null on an axis where MeasuresUse is false, and otherwise until
//     its source has recorded an hour.
//
// A zero is a measured zero.
type CapacityAxis struct {
	// Axis is the dimension: cpu, memory, storage, object_storage,
	// registry_storage, backup_storage, log_bytes_per_second, http_requests, pods or
	// objects.
	Axis string `json:"axis"`
	// Unit is "core", "byte", "byte_per_second", "count" or
	// "request_per_hour". A count (pods, objects) has a bound and a counted
	// figure and nothing else; HTTP requests are used only, an hour's requests
	// averaged over the hours the platform read; log_bytes_per_second is what apps and
	// jobs wrote to their logs, as bytes a second averaged over each hour,
	// against the rate the log store refuses lines over.
	Unit string `json:"unit"`
	// Bounded says, at organization scope, that the organization has a bound
	// on the axis, so Allowed and Counted exist; false on HTTP requests, which
	// have none yet, and on every axis of a project read.
	Bounded bool `json:"bounded,omitempty"`
	// Reserves says the axis has a reservation distinct from its use: limits
	// and volume sizes. False on object, registry and backup storage, where what
	// is stored is what counts, and on the counts.
	Reserves bool `json:"reserves"`
	// MeasuresUse says the platform reads use on this axis for at least one
	// kind of resource on it; Unmeasured names the kinds it does not.
	MeasuresUse bool     `json:"measures_use"`
	Allowed     *float64 `json:"allowed,omitempty"`
	Counts      string   `json:"counts,omitempty"`
	Counted     *float64 `json:"counted,omitempty"`
	OrgBound    string   `json:"org_bound,omitempty"`
	Reserved    *float64 `json:"reserved"`
	// ReservedHour is the start of the hour Reserved is from.
	ReservedHour *time.Time `json:"reserved_hour"`
	Used         *float64   `json:"used"`
	// UsedHour is the start of the hour Used is from, which may differ from
	// ReservedHour: each source records on its own clock.
	UsedHour *time.Time `json:"used_hour"`
	// Series is reserved and used over the window, one point per Step, each the
	// average held over the hours of its step that its source recorded.
	Series []CapacityPoint `json:"series"`
	// Rows are the projects (organization scope) or resources (project scope)
	// that book anything on this axis now, or reserved or used anything on it
	// in the window, largest reservation first. Where Counts is "booked" their
	// Counted figures sum to the axis's; on instances, the one count that
	// books, each row is what its holder books and nothing else.
	Rows []CapacityRow `json:"rows"`
	// Unmeasured names the kinds of resource whose reservation is on this axis
	// and whose use it does not read (runner, job, instance, volume).
	Unmeasured []string `json:"unmeasured,omitempty"`
}

// RequestQuotaRequest asks the operators to raise one of an organization's
// bounds. Axis is a bound tenants are refused by: cpu, memory, pods,
// storage, object_storage, objects, registry_storage or backup_storage.
// Wanted is the bound asked for in the axis's base unit, as CapacityAxis
// reports Allowed: cores, bytes or a count. It must be above the current one.
type RequestQuotaRequest struct {
	Axis   string  `json:"axis"`
	Wanted float64 `json:"wanted"`
	Note   string  `json:"note,omitempty"`
}

// SignupRequest redeems a signup code: the platform grants an organization
// named OrgName to Email, with the credit the code carries, and the account
// mail that follows is what proves the address. Code is the ten digits the
// code was printed with; spaces and dashes are ignored.
type SignupRequest struct {
	Code    string `json:"code"`
	Email   string `json:"email"`
	OrgName string `json:"org_name"`
}

// RequestCreditRequest asks the operators to let an organization on a pool
// credit keep running past it, or start again once it has stopped. Note says
// why, for the person who answers.
type RequestCreditRequest struct {
	Note string `json:"note,omitempty"`
}

// CreditRequest is an open request to let an organization keep running past
// its credit. It closes when the operators grant or add credit, or let the
// organization run past it, or after seven days; an organization holds at
// most one open request.
type CreditRequest struct {
	ID   string `json:"id"`
	Note string `json:"note,omitempty"`
	// RequestedBy is the address of the billing holder who asked, which the
	// operators answer.
	RequestedBy string    `json:"requested_by"`
	CreatedAt   time.Time `json:"created_at"`
}

// QuotaRequest is an open request to raise one of an organization's bounds.
// It closes when the operators change that bound, or after seven days; an
// organization holds at most one open request per axis.
type QuotaRequest struct {
	ID   string `json:"id"`
	Axis string `json:"axis"`
	// Wanted and Bound are in the axis's base unit, as CapacityAxis reports
	// Allowed. Bound is the axis's bound when the request was made, null when
	// it could not be read.
	Wanted float64  `json:"wanted"`
	Bound  *float64 `json:"bound"`
	Note   string   `json:"note,omitempty"`
	// RequestedBy is the address of the owner who asked, which the operators
	// answer.
	RequestedBy string    `json:"requested_by"`
	CreatedAt   time.Time `json:"created_at"`
}

// CapacityPoint is one step of an axis's series.
type CapacityPoint struct {
	Start time.Time `json:"start"`
	// Null as on CapacityAxis: no reading for the step, never a zero.
	Reserved *float64 `json:"reserved"`
	Used     *float64 `json:"used"`
}

// CapacityRow is one project or resource on an axis: what it books now, and
// what it reserved and used averaged over the window.
type CapacityRow struct {
	// Kind is project, app, instance, job, runner or bucket. At project scope a
	// row of kind project is what was measured on no resource of the project:
	// its registry share, its backups, a volume no resource owns. Two kinds
	// carry a booking and nothing else, and have no ID: workload, a Deployment
	// the platform did not render, named by Name; and volume, the volumes no
	// instance owns.
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// Deleted marks a row whose project or resource no longer exists, while
	// the record still holds what it used.
	Deleted bool `json:"deleted,omitempty"`
	// Counted is what the row books now, where the axis's Counts is "booked":
	// null on any other axis, and when the cluster could not be read. A zero
	// is a holder that books nothing now.
	Counted *float64 `json:"counted"`
	// UsedNow is what the row used in the hour the axis's UsedHour names,
	// beside Counted, so what a holder books and what it uses are read at one
	// moment. Set only where Counted is; null when that hour was not read, and
	// for a kind whose use is not measured (a runner, a job, a workload, a
	// volume), which is unknown rather than idle.
	UsedNow *float64 `json:"used_now"`
	// Null as on CapacityAxis.
	Reserved *float64 `json:"reserved"`
	Used     *float64 `json:"used"`
}

// Price is what one unit of a metered resource costs.
//
// The unit lives on the usage, not here — it is a property of how a resource is
// metered rather than of what it costs. UnitPrice is a decimal string: rates
// carry more precision than a cent (EUR 0.00005 per gib-hour is real) and JSON
// numbers are floats.
type Price struct {
	// PriceBook is the rate card this rate belongs to. A rate is a function of
	// who is billed as well as of when.
	PriceBook    string `json:"price_book"`
	ResourceType string `json:"resource_type"`
	// Unit is what one of the resource type is: core-hour, gib-hour, gb.
	// UnitPrice is per one of it.
	Unit          string    `json:"unit"`
	Currency      string    `json:"currency"`
	UnitPrice     string    `json:"unit_price"`
	EffectiveFrom time.Time `json:"effective_from"`
}

// Release is one released version of the product and what changed in it.
//
// ReleasedAt is when the release was recorded, not when its notes were last
// corrected: a typo fixed afterwards is still the same release
// (fogpipe/cloud-workspace#1045).
type Release struct {
	Version    string    `json:"version"`
	Notes      string    `json:"notes"`
	ReleasedAt time.Time `json:"released_at"`
}

// Changelog is what changed in each release, newest first.
//
// HasMore says the platform holds releases older than the last one here, so a
// surface offering "show more" knows whether to offer it — a page that lands on
// the last release is the same length as any other.
type Changelog struct {
	Releases []Release `json:"releases"`
	HasMore  bool      `json:"has_more"`
}

// OrgPriceList is the rates one org's own invoices will use, and the book they
// came from — as opposed to the published list, which every caller sees.
type OrgPriceList struct {
	PriceBook string   `json:"price_book"`
	Prices    []*Price `json:"prices"`
}

// QuoteRequest asks what one resource would cost before it exists, or after a
// change to its size. Exactly one of the four is set, each in the
// shape of the body that creates or resizes that kind, sizes only: the quote
// prices the same booking admission charges the spec for, at the
// organization's own rates, so it and the first invoice line agree.
type QuoteRequest struct {
	// App is an app at its limits between min_scale and max_scale; an unset
	// field takes the platform default, as a create does.
	App *ScaleRequest `json:"app,omitempty"`
	// Postgres is a managed instance at its size; the platform's instance
	// count, each instance's backup agent and the pooler's own pod are priced
	// in, since every one is metered.
	Postgres *QuotePostgres `json:"postgres,omitempty"`
	// Runner is the project's runner at its size and max_runners; the quote
	// runs from nothing (no job running) to every runner busy.
	Runner *QuoteRunner `json:"runner,omitempty"`
	// Job is one scheduled job: priced per hour a run takes, since a run is
	// billed for how long it ran, so the answer carries no month.
	Job *QuoteJob `json:"job,omitempty"`
	// Bucket is one bucket. A bucket has no size, so the answer has no fixed
	// lines: what it stores accrues, at the rate Accrues carries.
	Bucket *QuoteBucket `json:"bucket,omitempty"`
}

// QuoteBucket is a bucket create's half that a quote reads: nothing, since a
// bucket is billed only on what it stores.
type QuoteBucket struct{}

// QuotePostgres is the sizing half of CreatePostgresRequest.
type QuotePostgres struct {
	CPU     string `json:"cpu,omitempty"`
	Memory  string `json:"memory,omitempty"`
	Storage string `json:"storage,omitempty"`
	Pooler  bool   `json:"pooler,omitempty"`
}

// QuoteRunner is the sizing half of CreateRunnerRequest.
type QuoteRunner struct {
	Size       string          `json:"size,omitempty"`
	MaxRunners *int            `json:"max_runners,omitempty"`
	Builder    *RunnerBuilder  `json:"builder,omitempty"`
	Services   []RunnerService `json:"services,omitempty"`
}

// QuoteJob is what sizes a scheduled job's run: an HTTP target runs the
// platform's dispatcher, an app's job runs at the app's limits, an image of
// its own at the project's default limits.
type QuoteJob struct {
	App     string `json:"app,omitempty"`
	Image   string `json:"image,omitempty"`
	HTTPURL string `json:"http_url,omitempty"`
}

// Quote is what a spec would cost at the organization's rates: one
// line per resource type the spec is metered as, each a quantity per hour at
// the bottom and the top of the spec's range, and the money that makes.
//
// Every figure is a decimal string. The quantities and hourly amounts are
// exact; TotalMin and TotalMax are rounded once to the cent. A line with no
// rate in the book has no UnitPrice and no amount, and its type is named in
// Unpriced: the total leaves it out, and it is not free.
type Quote struct {
	Currency  string `json:"currency"`
	PriceBook string `json:"price_book"`
	// Hours is the month the monthly amounts are at (730). Zero for a job,
	// which is billed per run and so has no month: its lines carry quantities
	// and HourlyMin/HourlyMax per hour a run takes, and no amounts.
	Hours int         `json:"hours"`
	Lines []QuoteLine `json:"lines"`
	// HourlyMin and HourlyMax are what one hour costs at the bottom and the
	// top of the range; TotalMin and TotalMax the same over Hours.
	HourlyMin string `json:"hourly_min"`
	HourlyMax string `json:"hourly_max"`
	TotalMin  string `json:"total_min,omitempty"`
	TotalMax  string `json:"total_max,omitempty"`
	// Unpriced names every resource type here that the book has no rate for.
	Unpriced []string `json:"unpriced"`
	// Accrues is what the spec will be billed for on measured bytes as they
	// grow, which no size in the request can predict (an instance's backups, an
	// app's logs, what a bucket stores), each at its rate.
	Accrues []QuoteAccrual `json:"accrues"`
	// NotBilled names what the platform meters or serves for this kind and
	// does not bill: traffic.
	NotBilled []string `json:"not_billed"`
}

// QuoteAccrual is one resource type a quote cannot size, at its rate.
// UnitPrice is per Unit; MonthPrice is UnitPrice over the quote's Hours, set
// only for a per-hour unit (a GiB-hour), so no client works out a month. A
// type the book has no rate for is in Unpriced and carries neither.
type QuoteAccrual struct {
	ResourceType string `json:"resource_type"`
	Unit         string `json:"unit"`
	UnitPrice    string `json:"unit_price,omitempty"`
	MonthPrice   string `json:"month_price,omitempty"`
}

// QuoteLine is one resource type of a quote.
type QuoteLine struct {
	ResourceType string `json:"resource_type"`
	Unit         string `json:"unit"`
	// QuantityMin and QuantityMax are per hour: cores for a CPU line, GiB for
	// memory and storage.
	QuantityMin string `json:"quantity_min"`
	QuantityMax string `json:"quantity_max"`
	UnitPrice   string `json:"unit_price,omitempty"`
	// AmountMin and AmountMax are over the quote's Hours; absent on a job's.
	AmountMin string `json:"amount_min,omitempty"`
	AmountMax string `json:"amount_max,omitempty"`
}

// BillingAccount is what settles an org's usage. PriceBook and Currency are one
// pair — a rate cannot be read without both.
type BillingAccount struct {
	ID        string `json:"id"`
	OrgID     string `json:"org_id"`
	PriceBook string `json:"price_book"`
	Currency  string `json:"currency"`
	// StopAtZero holds the organization to its pool credit: once the pool is
	// used up, has ended or is withdrawn, the organization is suspended.
	StopAtZero bool `json:"stop_at_zero"`
	// Payments is the mode the account pays by card in: off, test or live,
	// set since PaymentsSince.
	Payments      string     `json:"payments"`
	PaymentsSince *time.Time `json:"payments_since,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// PaymentMethod is how an organization pays by card (#378). Payments is the
// mode the operators set it to: "off" when it does not pay by card, and then
// nothing else is set; "test" when it runs against the payment provider's test
// mode, where no money moves; "live" otherwise.
type PaymentMethod struct {
	Payments string `json:"payments"`
	// Card is the card on file every invoice is charged to, null until one
	// is added. The payment provider holds the card; this is what identifies
	// it.
	Card *Card `json:"card,omitempty"`
	// Setup is the latest attempt to add a card, while it is in flight or
	// when it ended without adding one since the card on file was added.
	Setup *CardSetup `json:"setup,omitempty"`
	// Mandate is the text a billing admin agrees to by adding a card. A
	// SetPaymentMethod names the version it showed.
	Mandate *Mandate `json:"mandate,omitempty"`
	// StopsWithoutCard says that with no card on file the organization is
	// stopped when its credit is used up: a card is what keeps it running
	// past the credit, and removing the card brings the stop back.
	StopsWithoutCard bool `json:"stops_without_card,omitempty"`
	// Removal says whether the card on file can be removed now, set while
	// one is on file.
	Removal *CardRemoval `json:"removal,omitempty"`
	// Unpaid is the invoices found unpaid, absent with none. With no card on
	// file, adding a card in the console pays them in one act: one on the
	// payment provider's page, the others charged to the card once it is
	// kept.
	Unpaid *UnpaidInvoices `json:"unpaid,omitempty"`
}

// UnpaidInvoices is the invoices found unpaid, oldest first, with what is left
// to pay of them in all.
type UnpaidInvoices struct {
	Invoices []InvoiceToPay `json:"invoices"`
	Total    string         `json:"total"`
	Currency string         `json:"currency"`
	// PaymentInFlight is a payment of an unpaid invoice that was opened on
	// the payment provider's page and is not finished, or is being confirmed.
	// It is finished, on its own page, before anything else is started; its
	// invoice is not among Invoices.
	PaymentInFlight string `json:"payment_in_flight,omitempty"`
}

// CardRemoval says whether the card on file can be removed. A card is
// replaced at any time, by adding another, and removed only when nothing in
// the organization costs money and nothing is owed or still to be invoiced.
// What stands in the way is named here, so it is known before anyone asks.
type CardRemoval struct {
	Allowed bool `json:"allowed"`
	// Resources are the resources that cost money while they exist, the
	// first twenty by project and name; ResourceCount is how many there are.
	Resources     []CardRemovalResource `json:"resources"`
	ResourceCount int                   `json:"resource_count"`
	// Invoices are the invoices not yet paid, oldest first.
	Invoices []InvoiceToPay `json:"invoices"`
	// UsageNotInvoiced is what the usage not yet invoiced comes to above the
	// organization's credit, absent with none. The month's invoice charges
	// it to the card. Currency is the one it and the invoices are in.
	UsageNotInvoiced string `json:"usage_not_invoiced,omitempty"`
	Currency         string `json:"currency,omitempty"`
}

// CardRemovalResource is one resource that costs money while it exists.
type CardRemovalResource struct {
	// Kind is app, instance, bucket, runner or job.
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
}

// InvoiceToPay is one invoice not yet paid.
type InvoiceToPay struct {
	ID string `json:"id"`
	// Number is the invoice's number, absent on a test document.
	Number      string    `json:"number,omitempty"`
	PeriodStart time.Time `json:"period_start"`
	// Outstanding is what is left to pay of it.
	Outstanding string `json:"outstanding"`
}

// Onboarding is where an organization stands with its onboarding: what comes
// before its first billable resource. An owner completes it in the console,
// with the invoice details set, by accepting the terms in force and asking for
// the service to start at once.
type Onboarding struct {
	// Required says the organization pays and so is onboarded before a
	// billable resource it could owe for. False for one that is not invoiced.
	Required bool `json:"required"`
	// Details says the invoice details are whole, name and address, which
	// onboarding waits on. A name and a country alone are not.
	Details bool `json:"details"`
	// Card says a card is on file, which onboarding waits on as well.
	Card bool `json:"card"`
	// Held says the organization runs on its credit alone and is stopped
	// when the credit is used up: it cannot owe, so its priced resources
	// are created without an onboarding.
	Held bool `json:"held"`
	// TermsVersion is the terms version in force, the one onboarding accepts.
	TermsVersion string `json:"terms_version"`
	// DPAVersion is the version in force of the data processing agreement,
	// accepted with the terms.
	DPAVersion string `json:"dpa_version"`
	// HasAgreement says an owner has accepted some version of the terms, at
	// onboarding or before it.
	HasAgreement bool `json:"has_agreement"`
	// OnboardedAt is when the organization was onboarded, OnboardedTerms the
	// terms version accepted then and OnboardedBy the address of the person
	// who did. All are absent until it is.
	OnboardedAt    *time.Time `json:"onboarded_at,omitempty"`
	OnboardedTerms string     `json:"onboarded_terms,omitempty"`
	OnboardedBy    string     `json:"onboarded_by,omitempty"`
}

// BillingDetails is who an organization's invoices are made out to: its
// legal name and address, and a VAT number when it is a business that has
// one. Empty until a billing admin sets it.
type BillingDetails struct {
	// LegalName is the company's registered name, or a person's name. Empty
	// until the details are set.
	LegalName    string `json:"legal_name,omitempty"`
	AddressLine1 string `json:"address_line1,omitempty"`
	AddressLine2 string `json:"address_line2,omitempty"`
	PostalCode   string `json:"postal_code,omitempty"`
	City         string `json:"city,omitempty"`
	// Country is the two-letter code of an EU member state.
	Country string `json:"country,omitempty"`
	// VATNumber is a business's VAT number with its country prefix, where it
	// has one.
	VATNumber string `json:"vat_number,omitempty"`
	// VATNumberStatus says whether the EU's VAT register (VIES) confirms the
	// VAT number: "unchecked" until it has answered, then "confirmed" or
	// "not_confirmed". Empty with no VAT number.
	VATNumberStatus string `json:"vat_number_status,omitempty"`
	// VATCheckedAt is when the register last answered for this number.
	VATCheckedAt *time.Time `json:"vat_checked_at,omitempty"`
	// VATTreatment is how invoices carry VAT: "reverse_charge" for an account
	// in another EU member state whose VAT number is confirmed, "standard"
	// (Swedish VAT) for everyone else. Empty until the details are set.
	VATTreatment string `json:"vat_treatment,omitempty"`
	// VATReverseChargeOnceConfirmed says the treatment is "standard" only
	// because the VAT number is still unchecked: once the register confirms
	// it, invoices are reverse charge. An invoice issued before then keeps
	// its VAT.
	VATReverseChargeOnceConfirmed bool `json:"vat_reverse_charge_once_confirmed,omitempty"`
	// UpdatedAt is when the details were last set, nil until they are.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// SetBillingDetailsRequest sets who an organization's invoices are made out
// to. Every field but AddressLine2 and VATNumber is required; a VAT number
// carries its country's prefix.
type SetBillingDetailsRequest struct {
	LegalName    string `json:"legal_name"`
	AddressLine1 string `json:"address_line1"`
	AddressLine2 string `json:"address_line2,omitempty"`
	PostalCode   string `json:"postal_code"`
	City         string `json:"city"`
	Country      string `json:"country"`
	VATNumber    string `json:"vat_number,omitempty"`
}

// Card is the card on file, as much of it as the platform sees: the payment
// provider holds the card, and the platform keeps its brand, last four digits
// and the month it expires (YYYY-MM).
type Card struct {
	Brand  string    `json:"brand"`
	Last4  string    `json:"last4"`
	Expiry string    `json:"expiry"`
	Since  time.Time `json:"since"`
}

// CardSetup is one attempt to add a card. Status is one of creating, open,
// pending, authorized (in flight), paid (added), failed, canceled, expired or
// not_created. CheckoutURL is where the card is entered, while it is open.
type CardSetup struct {
	Status        string    `json:"status"`
	CheckoutURL   string    `json:"checkout_url,omitempty"`
	FailureReason string    `json:"failure_reason,omitempty"`
	StartedAt     time.Time `json:"started_at"`
}

// Mandate is the versioned text a card is added under.
type Mandate struct {
	Version string `json:"version"`
	Text    string `json:"text"`
}

// InvoicePaymentInFlight names the payment of an invoice that has not
// finished. Purpose is "charge" for the card on file being charged, which
// nobody has to act on, and "pay_now" for a checkout a person opened, which
// may have been left unfinished.
type InvoicePaymentInFlight struct {
	ID      string `json:"id"`
	Purpose string `json:"purpose"`
}

// PayInvoiceRequest says which of two ways an invoice is paid, exactly one
// of them; a request naming neither is refused. CardOnFile charges the card
// on file, for an invoice found unpaid or issued with no card on file.
// Consent, the version of the card mandate the person agreed to, opens the
// payment provider's checkout, and the card the invoice is paid with there is
// kept as the card on file, replacing one already there. A version that is
// not the current one is refused.
//
// UnpaidTotal, with Consent, pays everything found unpaid in one act: it is
// what is left to pay of every unpaid invoice together, as the payment method
// read gave it and the person was shown. The invoice named is paid on the
// checkout, and once its card is kept the other unpaid invoices are charged
// to it, each once. Refused when the sum is no longer what is unpaid.
type PayInvoiceRequest struct {
	CardOnFile  bool   `json:"card_on_file,omitempty"`
	Consent     string `json:"consent,omitempty"`
	UnpaidTotal string `json:"unpaid_total,omitempty"`
}

// InvoicePayment is the answer to paying an invoice: the payment, and for a
// checkout where the person completes it, on the payment provider's page.
type InvoicePayment struct {
	PaymentID   string `json:"payment_id"`
	CheckoutURL string `json:"checkout_url,omitempty"`
}

// BillingPayment is one payment an organization made or started through the
// payment provider: what the provider's checkout returns the person to.
type BillingPayment struct {
	ID string `json:"id"`
	// Purpose is "setup" for adding a card (a payment of 0.00), "pay_now"
	// for an invoice paid on the provider's page, "charge" for the card on
	// file charged on an invoice's day.
	Purpose string `json:"purpose"`
	// Mode is "test" or "live": a test payment moves no money.
	Mode string `json:"mode"`
	// Status is one of creating, open, pending, authorized (in flight),
	// paid, failed, canceled, expired or not_created.
	Status   string `json:"status"`
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
	// InvoiceID is the invoice it pays, empty for a card setup.
	InvoiceID string `json:"invoice_id,omitempty"`
	// KeepsCard is a payment of an invoice made under the card mandate: once
	// paid, the card it was paid with is the card on file, unless
	// FailureReason says why it was not kept.
	KeepsCard bool `json:"keeps_card,omitempty"`
	// FailureReason is the provider's word for why it did not go through,
	// when it gave one.
	FailureReason string `json:"failure_reason,omitempty"`
	// CheckoutURL is where it is completed while it is in flight, given only
	// to the person who started it.
	CheckoutURL string `json:"checkout_url,omitempty"`
	// ThenCharges are the other unpaid invoices this payment was started to
	// pay as well: each is charged to the card once this payment is paid and
	// its card kept. Absent for a payment of one invoice alone.
	ThenCharges []ListedCharge `json:"then_charges,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// ListedCharge is one invoice a payment listed to be charged to the card it
// keeps.
type ListedCharge struct {
	InvoiceID string `json:"invoice_id"`
	// Number is the invoice's number, absent on a test document.
	Number      string    `json:"number,omitempty"`
	PeriodStart time.Time `json:"period_start"`
	// Amount is what was left to pay of it when the payment was started,
	// the most it is charged.
	Amount string `json:"amount"`
	// State is how it stands: waiting while the payment that listed it is in
	// flight; charging, paid or failed once the card is charged for it;
	// skipped when it was paid or credited meanwhile; card_not_kept when the
	// payment was paid and left no card on file; not_charged when the
	// payment did not go through.
	State string `json:"state"`
	// PaymentID is the charge made for it, once there is one.
	PaymentID string `json:"payment_id,omitempty"`
}

// SetPaymentMethodRequest starts adding a card. Consent is the version of the
// mandate text the caller showed and the billing admin agreed to; a version
// that is not the current one is refused.
type SetPaymentMethodRequest struct {
	Consent string `json:"consent"`
}

// Invoice is what an org owed for one closed period (#111). Amounts are decimal
// strings. An invoice is written once its month is complete and is final from
// then on (ADR-269).
type Invoice struct {
	ID               string    `json:"id"`
	BillingAccountID string    `json:"billing_account_id"`
	OrgID            string    `json:"org_id"`
	PeriodStart      time.Time `json:"period_start"`
	PeriodEnd        time.Time `json:"period_end"`
	Status           string    `json:"status"` // finalized, void
	Currency         string    `json:"currency"`
	// Total is the sum of the lines, excluding VAT.
	Total string `json:"total"`
	// Issued says the month was issued as an invoice: "invoice" for a
	// numbered one, "test" for the document of an account that pays in test
	// mode, which has no number and is not an invoice. Absent on a statement,
	// and then every field down to SEKRateDate is absent with it.
	Issued   string     `json:"issued,omitempty"`
	Number   string     `json:"number,omitempty"`
	IssuedAt *time.Time `json:"issued_at,omitempty"`
	// VATTreatment is "standard" or "reverse_charge", as the account was
	// when the invoice was issued; VATRate the percentage, VAT its amount
	// and Due what is to be paid, Total plus VAT.
	VATTreatment string `json:"vat_treatment,omitempty"`
	VATRate      string `json:"vat_rate,omitempty"`
	VAT          string `json:"vat,omitempty"`
	Due          string `json:"due,omitempty"`
	// VATSEK is the VAT in SEK where Swedish VAT is charged, at SEKRate, the
	// European Central Bank's reference rate of SEKRateDate.
	VATSEK      string `json:"vat_sek,omitempty"`
	SEKRate     string `json:"sek_rate,omitempty"`
	SEKRateDate string `json:"sek_rate_date,omitempty"`
	// DueBy is how an issued invoice is paid: "card", charged to the card on
	// file on ChargeOn, or "pay_now", paid on the invoice's page by then.
	// Until the invoice is found unpaid it follows the card on file: a card
	// added after it was issued is charged for it on ChargeOn. ChargeOn is
	// that day (YYYY-MM-DD), three days after issue. Both empty on a
	// statement.
	DueBy    string `json:"due_by,omitempty"`
	ChargeOn string `json:"charge_on,omitempty"`
	// PaymentStatus is "scheduled" until ChargeOn, "processing" while a
	// payment is in flight, "paid" while what it received covers what it
	// asks for, "credited" when its credit notes leave it asking for
	// nothing, or "unpaid" once the charge failed, the day passed with
	// nothing paid, or a card holder's dispute took the payment back. PaidAt
	// is when it was paid, UnpaidSince when it became unpaid, and SuspendsOn
	// when the organization is suspended if it is still unpaid. Empty on a
	// statement.
	PaymentStatus string     `json:"payment_status,omitempty"`
	PaidAt        *time.Time `json:"paid_at,omitempty"`
	UnpaidSince   *time.Time `json:"unpaid_since,omitempty"`
	SuspendsOn    *time.Time `json:"suspends_on,omitempty"`
	// InFlight is the payment of this invoice that is in flight while
	// PaymentStatus is "processing": its own read says how it stands.
	InFlight *InvoicePaymentInFlight `json:"payment_in_flight,omitempty"`
	// Credit is what the credit line took off this invoice, as a positive
	// amount; absent on an invoice with no credit line. WrittenOff is what
	// was used past a credit pool and is not owed, the same way. Usage at
	// the organization's rates is Total plus Credit plus WrittenOff.
	Credit      string     `json:"credit,omitempty"`
	WrittenOff  string     `json:"written_off,omitempty"`
	FinalizedAt *time.Time `json:"finalized_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	// CreditNotesTotal is what the issued invoice's credit notes took off,
	// VAT included, and Owed what it asks for now: Due less that. A payment
	// of it is for Owed. PaymentStatus is "credited" for one credited in
	// full before it was paid. Both empty on a statement; CreditNotesTotal
	// also on an invoice no credit note corrects.
	CreditNotesTotal string `json:"credit_notes_total,omitempty"`
	Owed             string `json:"owed,omitempty"`
	// Outstanding is what is left to pay of an issued invoice: Owed less
	// what it received, which is its payments less what was paid back to
	// the card (Refunded) and what a card holder's dispute took back
	// (ChargedBack). Below zero while more was paid than it asks for, until
	// that is paid back. Refunded and ChargedBack are empty while nothing
	// was.
	Outstanding string `json:"outstanding,omitempty"`
	Refunded    string `json:"refunded,omitempty"`
	ChargedBack string `json:"charged_back,omitempty"`
	// CreditNotes, Movements and Lines are populated only when fetching a
	// single invoice. Movements is what happened to an issued invoice's
	// money, oldest first: Due plus every movement's Amount is Outstanding.
	CreditNotes []*CreditNote      `json:"credit_notes,omitempty"`
	Movements   []*InvoiceMovement `json:"movements,omitempty"`
	Lines       []*InvoiceLineItem `json:"lines,omitempty"`
}

// The kinds of an InvoiceMovement.
const (
	// MovementNotPaid is the invoice first found unpaid: its charge failed,
	// no card was on file, or its day passed. It carries no amount.
	MovementNotPaid = "not_paid"
	// MovementCreditNote is a credit note taking its total off the invoice.
	MovementCreditNote = "credit_note"
	// MovementPayment is a card payment of the invoice.
	MovementPayment = "payment"
	// MovementRefund is money paid back to the card.
	MovementRefund = "refund"
	// MovementChargeback is a card holder's dispute taking a payment back,
	// and MovementChargebackReversed the bank deciding against it.
	MovementChargeback         = "chargeback"
	MovementChargebackReversed = "chargeback_reversed"
)

// InvoiceMovement is one thing that changed what an issued invoice has left
// to pay. Amount is a signed decimal as it moves what is left to pay: a
// credit note, a payment and a reversed dispute lower it and are negative, a
// refund and a dispute raise it and are positive. A movement of kind
// MovementNotPaid has no amount. ID is stable for the movement.
type InvoiceMovement struct {
	ID     string    `json:"id"`
	Kind   string    `json:"kind"`
	At     time.Time `json:"at"`
	Amount string    `json:"amount,omitempty"`
	// CreditNoteID is the credit note of a credit note's movement, and of a
	// refund a credit note made; Number that credit note's number, when it
	// has one. PaymentID is the payment of every other kind but not_paid.
	CreditNoteID string `json:"credit_note_id,omitempty"`
	Number       string `json:"number,omitempty"`
	PaymentID    string `json:"payment_id,omitempty"`
}

// CreditNote corrects an issued invoice: a document of its own, issued once
// and kept as issued, that takes Amount off the invoice, excluding VAT, with
// VAT at the invoice's rate. A numbered invoice's credit note has a number of
// its own; a test document's has none. VATSEK is its VAT in SEK at the
// invoice's own exchange rate, where the invoice charged Swedish VAT.
type CreditNote struct {
	ID          string    `json:"id"`
	InvoiceID   string    `json:"invoice_id"`
	OrgID       string    `json:"org_id"`
	Issued      string    `json:"issued"`
	Number      string    `json:"number,omitempty"`
	IssuedAt    time.Time `json:"issued_at"`
	Reason      string    `json:"reason"`
	Currency    string    `json:"currency"`
	Amount      string    `json:"amount"`
	VATRate     string    `json:"vat_rate"`
	VAT         string    `json:"vat"`
	Total       string    `json:"total"`
	VATSEK      string    `json:"vat_sek,omitempty"`
	SEKRate     string    `json:"sek_rate,omitempty"`
	SEKRateDate string    `json:"sek_rate_date,omitempty"`
}

// InvoiceLineItem is one (resource type, project, rate, usage month) component
// of an invoice.
//
// UnitPrice is the rate this was BILLED at, stored on the line rather than
// looked up — an invoice that referenced the current price would be rewritten by
// the next reprice and a dispute would have no evidence left.
//
// UsagePeriodStart is the month the line's usage belongs to: the invoice's own
// month, or an earlier one for usage that arrived after that month was invoiced
// and is billed on this one instead (ADR-269).
type InvoiceLineItem struct {
	// Kind is what the line is a sum of: "usage" at a rate, the "credit"
	// taken off the invoice, or "write_off", what an organization
	// held to its pool used past it. A line that is not usage names no
	// resource type, project or unit; its Description says what it is for.
	Kind             string    `json:"kind"`
	Description      string    `json:"description,omitempty"`
	ResourceType     string    `json:"resource_type"`
	ProjectID        string    `json:"project_id,omitempty"`
	ProjectName      string    `json:"project_name,omitempty"`
	Unit             string    `json:"unit"`
	UsagePeriodStart time.Time `json:"usage_period_start"`
	Quantity         string    `json:"quantity"`
	UnitPrice        string    `json:"unit_price"`
	Amount           string    `json:"amount"`
}

// BillingBudget is what an org means to spend in a period, with the percentages
// of it at which it wants to be told (#109). An alerting threshold, never a cap:
// nothing is refused when it is crossed. Amount is a decimal string like every
// other money value here.
type BillingBudget struct {
	OrgID      string    `json:"org_id"`
	Amount     string    `json:"amount"`
	Currency   string    `json:"currency"`
	Thresholds []int     `json:"thresholds"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// BillingBudgetAlert is one recorded threshold crossing. Amount is the estimate
// at the moment it crossed, which exists nowhere else afterwards — the estimate
// keeps moving.
type BillingBudgetAlert struct {
	OrgID            string    `json:"org_id"`
	PeriodStart      time.Time `json:"period_start"`
	ThresholdPercent int       `json:"threshold_percent"`
	Amount           string    `json:"amount"`
	BudgetAmount     string    `json:"budget_amount"`
	Currency         string    `json:"currency"`
	CreatedAt        time.Time `json:"created_at"`
}

// BudgetView is a budget together with the crossings recorded against it. Budget
// is null when the org has set none, which is an ordinary state.
type BudgetView struct {
	Budget *BillingBudget        `json:"budget"`
	Alerts []*BillingBudgetAlert `json:"alerts"`
}

// SetBudgetRequest sets an org's budget. Empty Thresholds means the defaults
// (50/90/100).
type SetBudgetRequest struct {
	Amount     string `json:"amount"`
	Currency   string `json:"currency,omitempty"`
	Thresholds []int  `json:"thresholds,omitempty"`
}

// UpdateProjectRequest is the request body for renaming a project.
type UpdateProjectRequest struct {
	DisplayName string `json:"display_name"`
}

// SetProjectEgressRequest is the request body for setting a project's egress
// mode, a route of its own: opening a project's network is an owner's act,
// renaming it an editor's.
type SetProjectEgressRequest struct {
	Egress string `json:"egress"`
}

// TrustBinding is a per-project OIDC federation trust binding: a repo (matched by
// SubjectPattern) on Issuer, carrying Audience, may assume ServiceAccountID.
type TrustBinding struct {
	ID string `json:"id"`
	// ProjectID is the project whose service account the binding admits.
	ProjectID        string    `json:"project_id"`
	Issuer           string    `json:"issuer"`
	Audience         string    `json:"audience"`
	SubjectPattern   string    `json:"subject_pattern"`
	ServiceAccountID string    `json:"service_account_id"`
	TokenTTLSeconds  int       `json:"token_ttl_seconds"`
	CreatedAt        time.Time `json:"created_at"`
}

// CreateTrustBindingRequest is the request body for creating a trust binding.
type CreateTrustBindingRequest struct {
	Issuer          string `json:"issuer"`
	Audience        string `json:"audience"`
	SubjectPattern  string `json:"subject_pattern"`
	ServiceAccount  string `json:"service_account"`
	TokenTTLSeconds int    `json:"token_ttl_seconds,omitempty"`
}

// AppEvent is one warning recorded against an app — a refused admission, an
// unpullable image, a crashing container.
type AppEvent struct {
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Source    string `json:"source"`
	Object    string `json:"object"`
	Count     int32  `json:"count"`
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// App represents a deployed application.
type App struct {
	ID             string   `json:"id"`
	ProjectID      string   `json:"project_id"`
	Name           string   `json:"name"`
	DisplayName    string   `json:"display_name"`
	URLSlug        string   `json:"url_slug"` // optional vanity host override (ADR-040); empty = derived host
	Image          string   `json:"image"`
	Release        string   `json:"release,omitempty"`         // user-named release currently live (#471)
	Template       string   `json:"template,omitempty"`        // catalog entry the app was deployed from (ADR-235); empty = the tenant's own image
	TemplateUpdate string   `json:"template_update,omitempty"` // the catalog's current version when newer than Release; empty = up to date, or no template
	Command        []string `json:"command,omitempty"`         // container entrypoint override (empty = image ENTRYPOINT)
	Args           []string `json:"args,omitempty"`            // container arguments (empty = image CMD)
	ReleaseCommand []string `json:"release_command,omitempty"` // run once per deploy, before the new version goes live
	Status         string   `json:"status"`
	URL            string   `json:"url"`
	Domains        []string `json:"domains"`
	// MinScale and MaxScale bound how many instances the app runs:
	// equal is a fixed size, a wider range autoscales on CPU between them.
	MinScale    int32   `json:"min_scale"`
	MaxScale    int32   `json:"max_scale"`
	CPULimit    string  `json:"cpu_limit"`
	MemoryLimit string  `json:"memory_limit"`
	Ingress     string  `json:"ingress"`
	Routes      []Route `json:"routes,omitempty"` // per-path visibility carve-outs (#501)
	Type        string  `json:"type"`             // "web" (HTTP service) or "worker" (no port, Service or hostname)
	Port        int     `json:"port"`             // the API decides it — 8080 on a web app, 0 on a worker
	// ServiceAccountID and ServiceAccount name the app's own identity (ADR-283):
	// one account per app, created and deleted with it, keyed in every binding
	// by its email. It holds nothing until granted. IdentityTokenFile is where
	// each of the app's pods finds the token that proves it is that account,
	// exchanged at POST /auth/token for a short-lived credential (ADR-285);
	// pkg/client does the exchange on its own when the file is named by
	// FPCLOUD_IDENTITY_TOKEN_FILE.
	ServiceAccountID  string   `json:"service_account_id"`
	ServiceAccount    string   `json:"service_account"`
	IdentityTokenFile string   `json:"identity_token_file"`
	IdentitySubject   string   `json:"identity_subject"`
	IdentityAudiences []string `json:"identity_audiences"`
	// ClusterToken is operator-set: the pods also carry their ServiceAccount's
	// token for the cluster's own API, for the one dashboard the platform runs.
	ClusterToken    bool             `json:"cluster_token,omitempty"`
	Probes          *ProbeOverrides  `json:"probes,omitempty"`           // each probe's path and timing; nil = every probe takes its default
	VolumeMounts    []VolumeMount    `json:"volume_mounts"`              // scratch directories (empty = none)
	SecurityContext *SecurityContext `json:"security_context,omitempty"` // pod/container hardening (nil = image default)
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
	// Firewall is the firewall attached to the app and what the edge enforces
	// of it, on a single read and on every row of a list. Nil when the app
	// has none.
	Firewall *FirewallRef `json:"firewall,omitempty"`
	// Access is everyone who reaches this resource: every binding through
	// which a member holds a permission on it, held on the resource or on its
	// project or organization, each with HeldOn. Set on a single read for a
	// caller who may read bindings on it, never on a list.
	Access []*IAMBinding `json:"access,omitempty"`
	// CallerPermissions is every permission the caller holds on this
	// resource, from a role on it, its project or its organization, on a
	// single read and on every row of a list. A list returns only the rows
	// the caller may read, so a member granted one resource finds it by name.
	// Omitted when the caller holds none.
	CallerPermissions []string `json:"caller_permissions,omitempty"`
}

// ProbeOverrides declares liveness, readiness and startup, each on its own —
// e.g. a liveness probe on a cheap, dependency-free path while readiness also
// checks a downstream. A nil field takes that probe's default: readiness a
// TCP connect, liveness and startup none.
type ProbeOverrides struct {
	Liveness  *ProbeSpec `json:"liveness,omitempty"`
	Readiness *ProbeSpec `json:"readiness,omitempty"`
	Startup   *ProbeSpec `json:"startup,omitempty"`
}

// ProbeSpec is one probe's HTTP path and timing, each field independently
// optional: an empty path is no HTTP probe, a zero timing field the probe's
// default.
// SuccessThreshold is only meaningful on Readiness — Kubernetes requires 1 for
// Liveness and Startup.
type ProbeSpec struct {
	Path                string `json:"path,omitempty"`
	InitialDelaySeconds int    `json:"initial_delay_seconds,omitempty"`
	PeriodSeconds       int    `json:"period_seconds,omitempty"`
	TimeoutSeconds      int    `json:"timeout_seconds,omitempty"`
	FailureThreshold    int    `json:"failure_threshold,omitempty"`
	SuccessThreshold    int    `json:"success_threshold,omitempty"`
}

// VolumeMount is a writable scratch directory at a container path. EmptyDir is
// the only kind; a later kind would be a sibling field, set instead of it. A
// file the app reads comes from a secret_ref with a path, not from a mount.
type VolumeMount struct {
	MountPath string    `json:"mount_path"`
	EmptyDir  *EmptyDir `json:"empty_dir,omitempty"`
}

// EmptyDir is a scratch directory on the node's disk, 1 GiB; the pod is
// evicted when it grows past that. Nothing about it is settable yet.
type EmptyDir struct{}

// SetVolumeMountsRequest replaces an app's mounts. An empty list removes them
// all. The app rolls onto the new set.
type SetVolumeMountsRequest struct {
	VolumeMounts []VolumeMount `json:"volume_mounts"`
}

// Route carves a path prefix out of an app's app-wide ingress visibility (#501).
// A route marked internal is withheld from the external ingress while staying
// reachable on the app's in-cluster address — where a scheduled job's self-call
// or an admin endpoint wants to live. Always-on mode, ingress=all only.
type Route struct {
	Path       string `json:"path"`       // path prefix, e.g. "/internal/"
	Visibility string `json:"visibility"` // "internal" or "public"
}

// SecurityContext hardens an app's pod/container (nil = image default).
type SecurityContext struct {
	RunAsUser              *int64 `json:"run_as_user,omitempty"`
	RunAsGroup             *int64 `json:"run_as_group,omitempty"`
	FSGroup                *int64 `json:"fs_group,omitempty"`
	RunAsNonRoot           bool   `json:"run_as_non_root,omitempty"`
	ReadOnlyRootFilesystem bool   `json:"read_only_root_filesystem,omitempty"`
}

// CreateAppRequest is the request body for creating an app.
type CreateAppRequest struct {
	Name            string           `json:"name"`
	DisplayName     string           `json:"display_name,omitempty"` // mutable cosmetic label; defaults to Name
	URLSlug         string           `json:"url_slug,omitempty"`     // optional vanity host override (ADR-040)
	Image           string           `json:"image"`
	Command         []string         `json:"command,omitempty"`
	Args            []string         `json:"args,omitempty"`
	ReleaseCommand  []string         `json:"release_command,omitempty"` // run once per deploy, before the new version goes live
	VolumeMounts    []VolumeMount    `json:"volume_mounts,omitempty"`
	SecurityContext *SecurityContext `json:"security_context,omitempty"`
	Port            int              `json:"port,omitempty"`
	// MinScale and MaxScale bound the instance count; nil takes the
	// platform default of one. Equal is a fixed size, a wider range autoscales
	// on CPU between them.
	MinScale *int32 `json:"min_scale,omitempty"`
	MaxScale *int32 `json:"max_scale,omitempty"`
	// CPULimit and MemoryLimit size one instance; empty takes the platform
	// default (500m, 512Mi), and a scale changes them afterwards.
	CPULimit    string  `json:"cpu_limit,omitempty"`
	MemoryLimit string  `json:"memory_limit,omitempty"`
	Ingress     string  `json:"ingress,omitempty"`
	Routes      []Route `json:"routes,omitempty"` // per-path visibility carve-outs (#501)
	// Type is the process type: "web" (default) serves HTTP behind a Service;
	// "worker" is a long-lived process with no port, Service or hostname. Frozen
	// at create — no update path changes it.
	Type string `json:"type,omitempty"`
	// EnvVars seeds the app's config store at create.
	// Env is plain by definition (#1069); a secret reaches the app through a
	// SecretEnv entry.
	EnvVars map[string]string `json:"env_vars,omitempty"`
	// SecretEnv are env entries referencing a project secret, by variable
	// (ADR-284 §7): delivered as the variable, or as a file at Path the
	// variable then names. Written before the first rollout is gated on the
	// release command, so a migration that reads one is created with it
	// (ADR-112).
	SecretEnv map[string]SecretRef `json:"secret_env,omitempty"`
	Probes    *ProbeOverrides      `json:"probes,omitempty"` // each probe's path and timing; nil = every probe takes its default
	// Firewall attaches a firewall, by id or by its name in the project, as
	// the app is created, so its route is written with the firewall from the
	// first write. Attaching after the create leaves the app served without
	// it until the edge has taken the attach.
	Firewall string `json:"firewall,omitempty"`

	// Release names the first revision, the one `app rollback` can aim at.
	// Left empty, the platform derives it from the image's tag (`web:v1.2.3`
	// is `v1.2.3`; a tag that repeats on another build gets the build's short
	// digest after it), as it does for every deploy.
	Release string `json:"release,omitempty"`
}

// UpdateProbesRequest replaces an app's per-probe liveness/readiness/startup
// overrides. nil clears them, reverting every probe to its default.
type UpdateProbesRequest struct {
	Probes *ProbeOverrides `json:"probes"`
}

// DeployRequest is the request body for deploying a new app revision.
type DeployRequest struct {
	Image string `json:"image"`
	// Release names the version this deploy publishes. Left empty, the
	// platform derives it from the image's tag, so every revision has a name
	// `app rollback` can aim at.
	Release string `json:"release,omitempty"`
	// ReleaseCommand is the release command this deploy is deployed with
	// (ADR-110). Nil leaves the app's stored command alone; non-nil sets it as
	// part of the deploy, so the deploy that introduces a migration is the
	// deploy that runs it. An empty slice drops the release phase.
	ReleaseCommand *[]string `json:"release_command,omitempty"`
}

// LogsRequest selects what GetAppLogs returns.
//
// Every read is answered from the platform's log store, Follow included, so it
// reaches past the pod that printed the lines and merges every replica
// (ADR-086). Since/Until bound the window and Tail caps how much of it comes
// back; with Follow the window is replayed and then followed, so Until is
// refused — a follow has no far end.
//
// Since and Until each take a Go duration meaning "ago" (e.g. "24h") or an
// RFC3339 timestamp. Empty Since reaches as far back as the store retains;
// empty Until means now. Zero Tail leaves the count to the server, which also
// bounds it.
type LogsQuery struct {
	Follow     bool   `query:"follow"`
	Tail       int    `query:"tail"`
	Since      string `query:"since"`
	Until      string `query:"until"`
	Timestamps bool   `query:"timestamps"`
	// Prefix names the replica that printed each line, and Pod narrows the
	// read to one replica: every read merges every replica, so these are how a
	// tenant tells which of them printed what.
	Prefix bool   `query:"prefix"`
	Pod    string `query:"pod"`
	// A web app's request lines are read beside its own (ADR-300 §7):
	// Source narrows to one kind ("app" or "requests"; empty is both), and
	// Status to the request lines carrying a code ("500") or a class ("5xx"),
	// which is refused with Source "app". Source "release" reads what the
	// app's release command printed instead, which neither default kind
	// includes. Source "denied" reads the requests a firewall refused, the
	// only lines that carry the client's address, kept 14 days; it is the one
	// Source a website takes, since a website's other lines are its requests.
	Source string `query:"source"`
	Status string `query:"status"`
	// Deployment narrows the read to the pods one deploy started: its serving
	// replicas, or with Source "release" its release command.
	Deployment string `query:"deployment"`
	// Format "json" asks for one JSON record per line (application/x-ndjson) in
	// place of text: an app line carries at, source, pod and line; a request
	// line its fields; and the last record, source "summary", how many
	// requests the edge served against how many lines the store holds.
	Format string `query:"format"`
	// Group "address" folds Source "denied" into one row per client address:
	// how many requests it made, the first and last of them, and the paths it
	// asked for most. Not with Follow.
	Group string `query:"group"`
}

// ScaleRequest is the request body for scaling an app. A nil bound keeps the
// app's current one.
type ScaleRequest struct {
	MinScale    *int32 `json:"min_scale,omitempty"`
	MaxScale    *int32 `json:"max_scale,omitempty"`
	CPULimit    string `json:"cpu_limit,omitempty"`
	MemoryLimit string `json:"memory_limit,omitempty"`
}

// UpdateAppRequest is the request body for PATCH /api/v1/apps/{appID}. Both fields
// are optional: display_name changes the app's cosmetic label (the frozen name is
// not renamable in place); url_slug sets or clears the optional vanity host override
// (ADR-040) — a non-nil pointer to "" clears it back to the derived host.
type UpdateAppRequest struct {
	DisplayName string  `json:"display_name,omitempty"`
	URLSlug     *string `json:"url_slug,omitempty"`
}

// UpdateCommandRequest is the request body for changing an app's container
// entrypoint override and arguments. Each field is optional: a nil pointer leaves
// the value untouched, a non-nil pointer (including an empty array) replaces it —
// an empty array clears the override back to the image defaults.
// SetSecurityContextRequest replaces an app's security context. A nil
// SecurityContext clears it back to the platform default.
type SetSecurityContextRequest struct {
	SecurityContext *SecurityContext `json:"security_context"`
}

type UpdateCommandRequest struct {
	Command        *[]string `json:"command,omitempty"`
	Args           *[]string `json:"args,omitempty"`
	ReleaseCommand *[]string `json:"release_command,omitempty"`
}

type UpdateIdentityAudiencesRequest struct {
	Audiences []string `json:"audiences"`
}

// UpdateRoutesRequest replaces an app's per-route visibility carve-outs (#501).
// Replace-in-full: an empty list clears every carve-out.
type UpdateRoutesRequest struct {
	Routes []Route `json:"routes"`
}

// RollbackRequest is the request body for rolling back an app to a previous
// release (#471).
type RollbackRequest struct {
	// Release is the release to return to; empty or "prev" means the one before
	// the current version.
	Release string `json:"release,omitempty"`
	// ConfirmMigrations proceeds past the warning that the rollback crosses
	// release commands, which are not reversed.
	ConfirmMigrations bool `json:"confirm_migrations,omitempty"`
}

// AppVersion is what an app is currently running (#471).
type AppVersion struct {
	AppID          string   `json:"app_id"`
	AppName        string   `json:"app_name"`
	Release        string   `json:"release,omitempty"`
	Image          string   `json:"image"`
	ResolvedImage  string   `json:"resolved_image,omitempty"`
	DeploymentID   string   `json:"deployment_id,omitempty"`
	Status         string   `json:"status"`
	Trigger        string   `json:"trigger,omitempty"`
	CommitSHA      string   `json:"commit_sha,omitempty"`
	ReleaseCommand []string `json:"release_command,omitempty"`
	DeployedAt     *string  `json:"deployed_at,omitempty"`
	DeployedBy     string   `json:"deployed_by,omitempty"`
}

// AppCVEList is what the scanner found in the image an app is running right
// now, resolved from the app's live digest rather than a tag (#934). The CVE
// rows are RegistryCVE so that this answer and `registry cves` stay one shape.
type AppCVEList struct {
	AppID   string `json:"app_id"`
	AppName string `json:"app_name"`
	// Image is the reference the app deploys, as written.
	Image string `json:"image"`
	// Digest is the pinned reference the running revision resolved to. Empty
	// exactly when State is ScanStateUnresolved.
	Digest string `json:"digest,omitempty"`
	// Repository is the project-relative repo name when the image is ours,
	// empty when State is ScanStateExternal.
	Repository string `json:"repository,omitempty"`
	// State is one of the ScanState* constants and is ALWAYS sent. The four
	// a scan record can produce, plus ScanStateExternal and
	// ScanStateUnresolved, which the app surface derives from the app's own
	// image reference and no scan record can ever carry.
	State string `json:"state"`
	// Reason carries the detail behind a refused, failed, external or
	// unresolved state. Empty for a scanned one.
	Reason string `json:"reason,omitempty"`
	// ScannedAt is when the scan that produced CVEs ran. Nil unless scanned.
	ScannedAt *time.Time `json:"scanned_at,omitempty"`
	// CVEs is meaningful only when State is ScanStateScanned.
	CVEs []RegistryCVE `json:"cves"`
}

// Postgres represents a managed Postgres instance.
type Postgres struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	Name        string `json:"name"`
	Database    string `json:"database"`
	DisplayName string `json:"display_name"`
	Engine      string `json:"engine"`
	Version     string `json:"version"`
	// Status is `provisioning` until the instance is ready for the first time,
	// then `running`; `degraded` once the platform has not been managing it for
	// longer than a switchover or a restart takes (it may still be serving, and
	// Problems says why); `unknown` when it has been ready and its state could
	// not be read by this request, which says nothing about the instance;
	// `deleting` once a delete was accepted. An instance that has never been
	// ready is never `unknown`. A create that cannot stand the instance up
	// answers with an error and leaves none.
	Status string `json:"status"`
	// Problems says why an instance is not as it should be. Always present, and
	// empty when nothing is wrong.
	Problems []StatusProblem `json:"problems"`
	// Host/Port are where the instance's primary is reached on the cluster
	// network: an address of the instance's own, named after it, which stays
	// the same for the instance's whole life. No credential rides on this
	// type: the owner credential lives in the project secret named by Secret
	// below, which an app mounts, and a person reads a live one with
	// `fpcloud instance connect`.
	Host string `json:"host"`
	// ReadHost is where the same instance's REPLICAS are reached, on the same
	// Port and with the same credential — a replica is not a second identity.
	// Every managed instance has one: its replica is included.
	//
	// READS HERE CAN BE STALE: replication is asynchronous, so a row committed
	// on the primary a moment ago may not have arrived, and a
	// read-your-own-write can miss. Send anything that must see everything
	// committed so far to Host. PostgresConnection.ReadHost carries the long
	// form of this, including why it is orthogonal to a read-only credential.
	//
	// Beside Host rather than only on PostgresConnection so that a Terraform
	// config can wire it into an app; deriving it downstream would have the
	// platform deriving one of its own addresses in three places
	// (fogpipe/cloud-workspace#862).
	ReadHost string `json:"read_host,omitempty"`
	// PoolHost is where the instance's pooler is reached, PgBouncer in front
	// of the primary, on the same Port and with the same credential. Empty
	// while the pooler is off. It pools per transaction, so a session that
	// needs prepared statements, LISTEN or an advisory lock uses Host.
	PoolHost string `json:"pool_host,omitempty"`
	Port     int32  `json:"port"`
	Pooler   bool   `json:"pooler"`
	// BackupsDisabled records a deliberate opt-out from the default-on backup
	// schedule every new instance gets. Set by
	// disabling backups in the backup config, cleared by enabling them.
	BackupsDisabled bool `json:"backups_disabled"`
	// CPU/Memory/Storage are the size the instance is running at and are what
	// UpdatePostgresRequest changes. Its replica runs at the same size and is
	// included. All three are read from the live cluster rather than from a
	// stored copy, so they report what is actually running, and all three are
	// empty when the cluster cannot be reached.
	CPU     string `json:"cpu,omitempty"`
	Memory  string `json:"memory,omitempty"`
	Storage string `json:"storage,omitempty"`
	// ReplicationLagSeconds is how far the replica trails the primary, read
	// from the live cluster. It is what makes the staleness of a read against
	// the replica endpoint a number a tenant can see rather than a warning they
	// have to trust (fogpipe/cloud-workspace#300).
	//
	// Nil when the cluster cannot be asked, which is NOT the same as zero: zero
	// is a replica that is caught up, and a platform that cannot measure must
	// not render as one that measured nothing wrong.
	ReplicationLagSeconds *float64 `json:"replication_lag_seconds,omitempty"`
	// Secrets names the project secrets holding this instance's credential, by
	// part (ADR-296): "url" is <name>-owner, the owner role's connection URL;
	// "password" is <name>-owner-password. Created with the instance,
	// rewritten together by rotate-password, deleted with it. Reference one
	// from an app's env to hand the app the instance.
	Secrets map[string]string `json:"secrets,omitempty"`
	// UsedBy is the apps whose env references one of them — the reference is
	// the bind, so this is "which apps use this instance".
	UsedBy    []string  `json:"used_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Access is everyone who reaches this resource: every binding through
	// which a member holds a permission on it, held on the resource or on its
	// project or organization, each with HeldOn. Set on a single read for a
	// caller who may read bindings on it, never on a list.
	Access []*IAMBinding `json:"access,omitempty"`
	// CallerPermissions is every permission the caller holds on this
	// resource, from a role on it, its project or its organization, on a
	// single read and on every row of a list. A list returns only the rows
	// the caller may read, so a member granted one resource finds it by name.
	// Omitted when the caller holds none.
	CallerPermissions []string `json:"caller_permissions,omitempty"`
}

// PostgresConnection is an instance's live connection info (GET
// /postgres/{id}/connection): a credential and the hosts the instance is
// reached at inside the cluster. From outside it, a tunnel reaches it
// (`fpcloud instance connect`).
type PostgresConnection struct {
	ProjectID string `json:"project_id"`
	Namespace string `json:"namespace"`
	Host      string `json:"host"`
	Port      int32  `json:"port"`
	Database  string `json:"database"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	URL       string `json:"url"`
	// ReadHost/ReadURL are where the same instance's REPLICAS are reached,
	// which every managed instance has: its replica is included.
	// Writes are refused there — Postgres answers `cannot execute INSERT in a
	// read-only transaction` — and the credential is the same one; a replica
	// is not a second identity.
	//
	// READS HERE CAN BE STALE. Replication is asynchronous, so a row committed
	// on the primary a moment ago may not have arrived. In particular a
	// read-your-own-write can miss: writing a row and immediately reading it
	// back through this endpoint can return the old value or nothing. Send any
	// query that must see everything committed so far to `URL`.
	//
	// Distinct from a read-only CREDENTIAL, which is about what a session is
	// permitted to do and still answers from the primary, so it is strongly
	// consistent. The two are orthogonal and compose
	// (fogpipe/cloud-workspace#300).
	ReadHost string `json:"read_host,omitempty"`
	ReadURL  string `json:"read_url,omitempty"`
	// PoolHost/PoolURL are where the instance's pooler is reached, absent
	// while the pooler is off.
	PoolHost string `json:"pool_host,omitempty"`
	PoolURL  string `json:"pool_url,omitempty"`
}

// CreatePostgresRequest is the request body for creating an instance.
type CreatePostgresRequest struct {
	Name        string `json:"name"`
	Database    string `json:"database,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Engine      string `json:"engine"`
	Version     string `json:"version,omitempty"`
	CPU         string `json:"cpu,omitempty"`
	Memory      string `json:"memory,omitempty"`
	Storage     string `json:"storage,omitempty"`
	Pooler      bool   `json:"pooler,omitempty"`
}

// UpdatePostgresRequest is the request body for reconciling an instance's spec.
// Empty strings and nil pointers mean "leave unchanged".
type UpdatePostgresRequest struct {
	DisplayName string `json:"display_name,omitempty"`
	CPU         string `json:"cpu,omitempty"`
	Memory      string `json:"memory,omitempty"`
	Storage     string `json:"storage,omitempty"`
	Version     string `json:"version,omitempty"`
	Pooler      *bool  `json:"pooler,omitempty"`
}

// Bucket is a managed S3 object-storage bucket on the Garage store (ADR-039).
// Nothing on it carries its key: the key's two values are the project secrets
// Secrets names (ADR-296), referenced from an app's env or read on purpose
// through the audited value read (ADR-281, ADR-303).
type Bucket struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	Name        string    `json:"name"`
	GlobalAlias string    `json:"global_alias,omitempty"`
	Region      string    `json:"region,omitempty"`
	Endpoint    string    `json:"endpoint,omitempty"`
	UsedBytes   *int64    `json:"used_bytes,omitempty"`
	ObjectCount *int64    `json:"object_count,omitempty"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	// PublicRead is whether the bucket's objects can be read without a
	// signature (ADR-161). A website is a bucket that is public and carries the
	// serving conventions below; the conventions imply the property, and
	// nothing implies the conventions.
	PublicRead bool `json:"public_read"`

	// Static-website serving conventions on Garage's s3_web plane (#342).
	WebsiteEnabled       bool   `json:"website_enabled"`
	WebsiteIndexDocument string `json:"website_index_document,omitempty"`
	WebsiteErrorDocument string `json:"website_error_document,omitempty"`
	URLSlug              string `json:"url_slug"`
	// URL is where the bucket answers, present whenever PublicRead: the
	// platform host while that is served, the tenant's own domain once one is
	// active (ADR-130).
	URL string `json:"url,omitempty"`
	// TLSStatus is the website's platform-host certificate, issued or pending;
	// TLSReason and TLSNextAttempt say what is in its way while an issuance or
	// a renewal fails, as on Domain. On a single bucket read with a website; a
	// custom domain's certificate is on the domain.
	TLSStatus      string     `json:"tls_status,omitempty"`
	TLSReason      string     `json:"tls_reason,omitempty"`
	TLSNextAttempt *time.Time `json:"tls_next_attempt,omitempty"`
	WebsiteVersion int        `json:"website_version"`

	// Secrets names the project secrets holding this bucket's read+write key,
	// by part (ADR-296): "access_key_id" is <name>-access-key-id and
	// "secret_access_key" is <name>-secret-access-key. Reference them from an
	// app's env as AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY to hand the app
	// the bucket; the endpoint and the region are plain facts on the bucket.
	Secrets map[string]string `json:"secrets,omitempty"`
	UsedBy  []string          `json:"used_by,omitempty"` // apps whose env references one; the reference is the bind
	// Firewall is the firewall attached to the bucket's website and what the
	// edge enforces of it. Nil when the website has none.
	Firewall *FirewallRef `json:"firewall,omitempty"`
	// Access is everyone who reaches this resource: every binding through
	// which a member holds a permission on it, held on the resource or on its
	// project or organization, each with HeldOn. Set on a single read for a
	// caller who may read bindings on it, never on a list.
	Access []*IAMBinding `json:"access,omitempty"`
	// CallerPermissions is every permission the caller holds on this
	// resource, from a role on it, its project or its organization, on a
	// single read and on every row of a list. A list returns only the rows
	// the caller may read, so a member granted one resource finds it by name.
	// Omitted when the caller holds none.
	CallerPermissions []string `json:"caller_permissions,omitempty"`
}

// WebsiteVersion is one published version of a static site (#476). It exists
// because the site was flipped onto it, not because its files are in the
// bucket — an upload whose publish never completed leaves those behind too.
// Retained says the files are still there to serve; Live is the current one.
type WebsiteVersion struct {
	Version     int       `json:"version"`
	PublishedAt time.Time `json:"published_at"`
	Retained    bool      `json:"retained"`
	Live        bool      `json:"live"`
}

// SetBucketURLSlugRequest is the request body for setting (or clearing, with
// "") a bucket website's vanity host label.
type SetBucketURLSlugRequest struct {
	URLSlug string `json:"url_slug"`
}

// CreateBucketRequest is the request body for creating a bucket. A bucket has
// no size: the organization is bounded on what its buckets store.
type CreateBucketRequest struct {
	Name string `json:"name"`
	// PublicRead makes the bucket's objects readable without a signature from
	// the moment it exists (ADR-161). Nil leaves it private.
	PublicRead *bool `json:"public_read,omitempty"`
	// Firewall attaches a firewall, by id or by its name in the project, to
	// the bucket's website as the bucket is created, so the first route the
	// site is given already enforces it.
	Firewall string `json:"firewall,omitempty"`
}

// SetBucketWebsiteRequest is the request body for toggling static-website
// serving on a bucket (#342). Enabling makes the bucket world-readable over
// HTTP; the index/error documents are optional (index defaults to index.html).
type SetBucketWebsiteRequest struct {
	Enabled       bool   `json:"enabled"`
	IndexDocument string `json:"index_document,omitempty"`
	ErrorDocument string `json:"error_document,omitempty"`
	// Firewall attaches a firewall, by id or by its name in the project,
	// before the site is served, so a website enabled with one is never
	// served without it. Empty leaves the website's firewall as it is.
	Firewall string `json:"firewall,omitempty"`
}

// SetBucketPublicReadRequest is the request body for whether a bucket's objects
// can be read without a signature (ADR-161).
type SetBucketPublicReadRequest struct {
	PublicRead bool `json:"public_read"`
}

// PublishBucketWebsiteRequest is the request body for atomically flipping a
// website bucket to an already-uploaded version (#439).
type PublishBucketWebsiteRequest struct {
	Version int `json:"version"`
}

// BucketLifecycleRule expires objects on a bucket by age (#498). It is keyed by
// the prefix it applies to (empty = the whole bucket), so one bucket can expire
// derived artefacts under one prefix while everything else is kept forever.
// ExpireDays deletes objects older than N days; AbortIncompleteUploadDays
// reclaims the parts of multipart uploads that were never completed. 0 = not set.
type BucketLifecycleRule struct {
	ID                        string    `json:"id"`
	BucketID                  string    `json:"bucket_id"`
	Prefix                    string    `json:"prefix"`
	ExpireDays                int       `json:"expire_days"`
	AbortIncompleteUploadDays int       `json:"abort_incomplete_upload_days"`
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

// SetBucketLifecycleRuleRequest upserts the expiry rule for one prefix; other
// prefixes' rules are untouched.
type SetBucketLifecycleRuleRequest struct {
	Prefix                    string `json:"prefix"`
	ExpireDays                int    `json:"expire_days,omitempty"`
	AbortIncompleteUploadDays int    `json:"abort_incomplete_upload_days,omitempty"`
}

// BucketCORSRule is one cross-origin rule on a bucket (#887) — the S3 CORSRule
// shape, which is also what R2 and the Terraform providers for both expose.
//
// It governs what a browser may do against the bucket directly, and only that:
// a request made from a server is not cross-origin and never sends a preflight.
// A presigned url is no substitute — the preflight carries no signature, so the
// browser is refused before authorization is consulted.
//
// The set is ordered and the order matters: the store answers with the first
// rule whose origin matches.
type BucketCORSRule struct {
	ID             string    `json:"id"`
	BucketID       string    `json:"bucket_id"`
	Position       int       `json:"position"`
	AllowedOrigins []string  `json:"allowed_origins"`
	AllowedMethods []string  `json:"allowed_methods"`
	AllowedHeaders []string  `json:"allowed_headers"`
	ExposeHeaders  []string  `json:"expose_headers"`
	MaxAgeSeconds  int       `json:"max_age_seconds"`
	CreatedAt      time.Time `json:"created_at"`
}

// SetBucketCORSRequest replaces a bucket's whole CORS configuration. Whole-set
// rather than per-rule because a rule has no key to address it by, and the
// object store's own PutBucketCors replaces the entire document too. An empty
// list means "allow no cross-origin access".
type SetBucketCORSRequest struct {
	Rules []BucketCORSRuleRequest `json:"rules"`
}

// BucketCORSRuleRequest is one rule in that configuration.
type BucketCORSRuleRequest struct {
	AllowedOrigins []string `json:"allowed_origins"`
	AllowedMethods []string `json:"allowed_methods"`
	AllowedHeaders []string `json:"allowed_headers,omitempty"`
	ExposeHeaders  []string `json:"expose_headers,omitempty"`
	MaxAgeSeconds  int      `json:"max_age_seconds,omitempty"`
}

// BucketKey is a scoped S3 access key for a bucket. SecretAccessKey is only
// populated when the key is created.
type BucketKey struct {
	ID              string    `json:"id"`
	BucketID        string    `json:"bucket_id"`
	AccessKeyID     string    `json:"access_key_id"`
	Name            string    `json:"name,omitempty"`
	CanRead         bool      `json:"can_read"`
	CanWrite        bool      `json:"can_write"`
	CanOwner        bool      `json:"can_owner"`
	SecretAccessKey string    `json:"secret_access_key,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// CreateBucketKeyRequest is the request body for minting a scoped access key.
type CreateBucketKeyRequest struct {
	Name  string `json:"name,omitempty"`
	Read  bool   `json:"read"`
	Write bool   `json:"write"`
	Owner bool   `json:"owner"`
}

// UpdateBucketKeyPermissionsRequest is the request body for changing a key's grants.
type UpdateBucketKeyPermissionsRequest struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
	Owner bool `json:"owner"`
}

// BucketCredentials are the S3 connection details for a bucket. SecretAccessKey
// is only present when a fresh key was minted.
type BucketCredentials struct {
	Bucket          string `json:"bucket"`
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	Note            string `json:"note,omitempty"`
}

// S3Credentials is the object-store credential of the caller's identity: the
// one key the store holds for it, carrying per bucket what the identity's
// bindings grant. The field names are the AWS container-credentials contract,
// so an SDK pointed at the route reads it unchanged; Token is always empty.
type S3Credentials struct {
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	Token           string    `json:"Token"`
	Expiration      time.Time `json:"Expiration"`
}

// ObjectInfo is a single stored object in the in-browser object browser (#268).
type ObjectInfo struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"last_modified"`
}

// ObjectListing is one page of a bucket's objects under a prefix; Prefixes are
// the "folder" common-prefixes when a delimiter is used (#268).
type ObjectListing struct {
	Prefixes []string     `json:"prefixes"`
	Objects  []ObjectInfo `json:"objects"`
}

// PresignObjectRequest is the request body for minting a presigned object URL.
type PresignObjectRequest struct {
	Key     string `json:"key"`
	Method  string `json:"method"`            // GET (download) or PUT (upload)
	Expires int    `json:"expires,omitempty"` // seconds; clamped server-side
}

// PresignResponse is a presigned S3 URL the browser uses to GET/PUT an object
// directly against the object store — bytes never transit the API (#268).
type PresignResponse struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Expires int               `json:"expires"`
}

// Domain represents a custom domain attached to an application.
type Domain struct {
	ID        string `json:"id"`
	AppID     string `json:"app_id,omitempty"`
	BucketID  string `json:"bucket_id,omitempty"`
	Domain    string `json:"domain"`
	Mode      string `json:"mode"`
	Status    string `json:"status"`
	TLSStatus string `json:"tls_status"`
	// TLSReason is what stands between the domain and its certificate while an
	// issuance or a renewal is failing: "dns" (the name does not point here;
	// the verification says what to point it at), "unreachable" (something in
	// front of the platform answered the check), "rate_limited" (the CA, for
	// now) or "platform" (ours, and alerted). TLSNextAttempt is when the next
	// try is. Both empty when nothing is in the way.
	TLSReason         string     `json:"tls_reason,omitempty"`
	TLSNextAttempt    *time.Time `json:"tls_next_attempt,omitempty"`
	VerificationToken string     `json:"verification_token,omitempty"`
	VerifiedAt        *time.Time `json:"verified_at,omitempty"`
	// Routes fan the host out to other apps by path prefix (#581, ADR-060);
	// AppID above is the catch-all "/" backend.
	Routes    []DomainRoute `json:"routes,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// DomainRoute sends one path prefix of a hostname to a backend app (#581,
// ADR-060) — the cross-app counterpart to Route, which selects a path's
// visibility within one app. The request path reaches the backend unmodified.
type DomainRoute struct {
	Path    string `json:"path"`               // path prefix, e.g. "/api/"
	AppID   string `json:"app_id"`             // backend app; always-on, same project as the domain
	AppName string `json:"app_name,omitempty"` // joined for display; ignored on write
}

// DomainRequest is the request body for adding or removing a domain.
type DomainRequest struct {
	Domain string `json:"domain"`
	// Mode selects the attachment behavior (ADR-044); empty defaults to "verified".
	Mode string `json:"mode,omitempty"`
}

// SetDomainRoutesRequest replaces a domain's path->app route table (#581).
// Replace-in-full: an empty list clears the fan-out.
type SetDomainRoutesRequest struct {
	Routes []DomainRoute `json:"routes"`
}

// Domain attachment modes (ADR-044).
const (
	DomainModeVerified = "verified"
	DomainModeOnDemand = "on_demand"
	DomainModeDNS      = "dns"
)

// CheckState is the outcome of one verification check on a custom domain.
type CheckState string

// Verification check outcomes (#574).
const (
	// CheckVerified means the check ran and passed.
	CheckVerified CheckState = "verified"
	// CheckNotRequired means the domain's mode exempts it from the check, so
	// nothing was looked up and there is no record for the tenant to add.
	CheckNotRequired CheckState = "not_required"
	// CheckPending means the check ran and has not passed yet.
	CheckPending CheckState = "pending"
)

// CheckStates is every value CheckState can take. Declaring the set — rather
// than leaving it implied by the constants — is what lets the console's
// generated types spell the field as a union instead of a bare string.
var CheckStates = []CheckState{CheckVerified, CheckNotRequired, CheckPending}

type DNSReason string

const (
	DNSNoRecord        DNSReason = "no_record"
	DNSWrongValue      DNSReason = "wrong_value"
	DNSPointsElsewhere DNSReason = "points_elsewhere"
	DNSLookupFailed    DNSReason = "lookup_failed"
)

// DomainVerification is the ownership/pointing/cert breakdown for a custom
// domain plus the exact DNS records the tenant still needs to configure.
type DomainVerification struct {
	Domain *Domain `json:"domain"`
	// TXTOwnership and DNSPointing are tri-state (#574): a mode that skips a
	// check (ADR-044) reports CheckNotRequired, so "we never looked at this"
	// is no longer spelled the same way as a pass or a failure.
	TXTOwnership   CheckState `json:"txt_ownership"`
	DNSPointing    CheckState `json:"dns_pointing"`
	CertReady      bool       `json:"cert_ready"`
	CertReason     string     `json:"cert_reason,omitempty"`
	CertExpiry     string     `json:"cert_expiry,omitempty"`
	TXTRecordName  string     `json:"txt_record_name"`
	TXTRecordValue string     `json:"txt_record_value"`
	PointingType   string     `json:"pointing_type"`
	PointingName   string     `json:"pointing_name"`
	PointingValue  string     `json:"pointing_value"`
	TXTFound       []string   `json:"txt_found,omitempty"`
	TXTReason      DNSReason  `json:"txt_reason,omitempty"`
	PointingFound  []string   `json:"pointing_found,omitempty"`
	PointingReason DNSReason  `json:"pointing_reason,omitempty"`
	// AcmeCNAMEName/AcmeCNAMEValue are the one-time ACME DNS-01 delegation CNAME
	// a dns-mode domain must add; empty for every other mode.
	AcmeCNAMEName  string `json:"acme_cname_name,omitempty"`
	AcmeCNAMEValue string `json:"acme_cname_value,omitempty"`
}

// AppConfig represents one of an application's environment variables. Env is
// plain by definition (#1069); secret material is a mounted project secret.
type AppConfig struct {
	ID    string `json:"id"`
	AppID string `json:"app_id"`
	Key   string `json:"key"`
	// Value is the literal the variable holds; empty on a reference, whose
	// value is the secret's and never read back.
	Value string `json:"value"`
	// SecretRef is set when the entry references a secret (ADR-284 §7).
	SecretRef *SecretRef `json:"secret_ref,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// SecretRef names the secret an env entry delivers and how: as the variable's
// value, or, with Path, as a file at that path the variable names. Secret is a
// project secret's name, or "org/<name>" for one of the organization's
// (ADR-287).
type SecretRef struct {
	Secret string `json:"secret"`
	Path   string `json:"path,omitempty"`
}

// ConfigEntry is one env entry an UpdateConfigRequest sets: a literal Value,
// or a SecretRef delivered as the variable or as a file the variable names.
type ConfigEntry struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
	// SecretRef makes the entry a reference; Value is then empty.
	SecretRef *SecretRef `json:"secret_ref,omitempty"`
}

// UpdateConfigRequest is one change to an app's env: the entries it sets and
// the keys it removes, applied together and rolled out once. A key named twice,
// or an unset of a key that is not set, refuses the whole change.
type UpdateConfigRequest struct {
	Set   []ConfigEntry `json:"set,omitempty"`
	Unset []string      `json:"unset,omitempty"`
}

// UpdateConfigResponse is the app's whole env after a change, with a warning
// for each literal whose key reads like a credential's.
type UpdateConfigResponse struct {
	Config   []*AppConfig `json:"config"`
	Warnings []string     `json:"warnings,omitempty"`
}

// Secret is a named secret value in a project or in an organization
// (ADR-243, ADR-287). The value is carried by the value read alone (ADR-289)
// and reaches an app through an env entry referencing it
// (AppConfig.SecretRef), as the variable or as a file (ADR-284 §7). A project
// secret owned by an instance holds one part of that instance's credential
// (its URL or its password), rotated with `instance rotate-password`; one owned by
// a bucket holds its key id or its secret key (ADR-296). An organization
// secret is referenced as "org/<name>" by an app in any of the
// organization's projects.
type Secret struct {
	ID string `json:"id"`
	// Scope is "project" or "organization"; exactly one of ProjectID and
	// OrganizationID is set.
	Scope           string `json:"scope"`
	ProjectID       string `json:"project_id,omitempty"`
	OrganizationID  string `json:"organization_id,omitempty"`
	Name            string `json:"name"`
	OwnerPostgresID string `json:"owner_postgres_id,omitempty"`
	Database        string `json:"database,omitempty"`
	OwnerBucketID   string `json:"owner_bucket_id,omitempty"`
	// OwnerAppID is set on a secret a template generated for the app
	// (ADR-297): it is deleted with the app, and the tenant still reads and
	// rotates it.
	OwnerAppID string `json:"owner_app_id,omitempty"`
	// Part is which of its owner's credential values an owned secret holds:
	// "url" or "password" for an instance, "access_key_id" or
	// "secret_access_key" for a bucket. Empty on a tenant's own secret.
	Part string `json:"part,omitempty"`
	// UsedBy is the apps whose env references the secret; the reference is the
	// bind. An organization secret's are "<project>/<app>".
	UsedBy    []string  `json:"used_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Access is everyone who reaches this resource: every binding through
	// which a member holds a permission on it, held on the resource or on its
	// project or organization, each with HeldOn. Set on a single read for a
	// caller who may read bindings on it, never on a list.
	Access []*IAMBinding `json:"access,omitempty"`
	// CallerPermissions is every permission the caller holds on this
	// resource, from a role on it, its project or its organization, on a
	// single read and on every row of a list. A list returns only the rows
	// the caller may read, so a member granted one resource finds it by name.
	// Omitted when the caller holds none.
	CallerPermissions []string `json:"caller_permissions,omitempty"`
}

// SecretValue is a secret's value, carried by the value read alone and by no
// other response (ADR-289).
type SecretValue struct {
	Value string `json:"value"`
}

// CreateSecretRequest creates a named secret in a project or an organization.
type CreateSecretRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// UpdateSecretRequest replaces a secret's value; the name is fixed.
type UpdateSecretRequest struct {
	Value string `json:"value"`
}

// User represents a registered platform user.
type User struct {
	ID             string    `json:"id"`
	Email          string    `json:"email"`
	Name           string    `json:"name"`
	OrganizationID string    `json:"organization_id"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
}

// Organization represents a platform organization.
//
// Two identifiers, no more. ShortID is opaque and frozen and is what every
// namespace, image path and hostname is built from; DisplayName is the readable
// one and can be changed freely, precisely because nothing derives from it.
type Organization struct {
	ID          string `json:"id"`
	ShortID     string `json:"short_id"`
	DisplayName string `json:"display_name"`

	// SuspendedAt is when the organization was stopped for having used the
	// credit it runs on alone, and SuspendedReason why: "credit_used_up" or
	// "no_credit". Both absent while it runs. While suspended its apps, jobs
	// and runners are stopped and changes are refused; reading, exporting and
	// deleting still work.
	SuspendedAt     *time.Time `json:"suspended_at,omitempty"`
	SuspendedReason string     `json:"suspended_reason,omitempty"`

	// DeletesAfter is the day after which the organization is deleted with
	// its data, once it has been told so: the day its notice named. Absent
	// for an organization no deletion has been announced to.
	DeletesAfter *time.Time `json:"deletes_after,omitempty"`

	// Role and BillingRole are the caller's own roles in the org: its org role
	// (owner, editor, viewer) and its billing role (billing.viewer,
	// billing.admin). Either is absent when the caller holds none, so an org
	// reached through a project role alone carries neither and one reached
	// through a billing role alone carries only BillingRole. Set on the reads a
	// caller makes of its own orgs (the org list, a get, an update), never on an
	// operator's reads of every org.
	Role        string `json:"role,omitempty"`
	BillingRole string `json:"billing_role,omitempty"`
	// CallerPermissions is every permission the caller holds on the
	// organization itself, flattened from every role, on the same reads Role
	// is set on. Omitted when the caller holds none.
	CallerPermissions []string `json:"caller_permissions,omitempty"`

	// The org's resource ceiling, shared by every project it owns. A project
	// carries no ceiling of its own: a tenant decides how many projects it has,
	// so bounding each one bounded a number the tenant could raise by creating
	// another.
	MaxCPU     string `json:"max_cpu"`
	MaxMemory  string `json:"max_memory"`
	MaxPods    int    `json:"max_pods"`
	MaxStorage string `json:"max_storage"`

	// Every metered type is bounded by the org (ADR-128), and these four are
	// the ones Kubernetes cannot count: object storage, the registry and managed
	// backups are what its projects were last measured to hold.
	//
	// Backups are the largest of them and were the last to get an axis: the
	// archive bucket carries no quota on purpose, its row is not in `buckets`,
	// and being unmetered kept it out of the check that every bounded type has
	// a ceiling at all (ADR-177).
	MaxObjectStorage   string `json:"max_object_storage"`
	MaxObjects         int64  `json:"max_objects"`
	MaxRegistryStorage string `json:"max_registry_storage"`
	MaxBackupStorage   string `json:"max_backup_storage"`

	// MaxLogBytesPerSecond is the bytes a second the organization's apps and jobs may
	// write to their logs, enforced by the log store: a line over it is
	// refused and not billed. Capacity reports it as the log_bytes_per_second dimension.
	MaxLogBytesPerSecond int64 `json:"max_log_bytes_per_second"`

	// UsedRegistryBytes is what the org's projects were last measured to hold
	// in the registry, beside the ceiling it is refused against (ADR-128,
	// fogpipe/cloud-workspace#284). RegistryMeasuredAt is when; zero means no
	// project of the org has ever been measured, which is not the same as
	// holding nothing.
	UsedRegistryBytes  int64     `json:"used_registry_bytes"`
	RegistryMeasuredAt time.Time `json:"registry_measured_at,omitempty"`

	// UsedBackupBytes is the same reading for managed backups — the spend
	// against MaxBackupStorage (ADR-177). BackupMeasuredAt is when; zero means
	// no project has ever been measured, which is not the same as holding no
	// archives.
	UsedBackupBytes  int64     `json:"used_backup_bytes"`
	BackupMeasuredAt time.Time `json:"backup_measured_at,omitempty"`

	CreatedAt time.Time `json:"created_at"`
}

// UpdateOrgRequest is the request body for updating an organization.
// DisplayName changes the mutable cosmetic label.
type UpdateOrgRequest struct {
	DisplayName string `json:"display_name,omitempty"`
}

// SetupWebhookRequest is the request body for setting up a webhook.
type SetupWebhookRequest struct {
	Repo         string `json:"repo"`
	Branch       string `json:"branch"`
	ImagePattern string `json:"image_pattern"`
}

// AppWebhook represents a webhook configuration (returned from setup).
type AppWebhook struct {
	ID            string  `json:"id"`
	AppID         string  `json:"app_id"`
	Provider      string  `json:"provider"`
	Repo          string  `json:"repo"`
	Branch        string  `json:"branch"`
	ImagePattern  string  `json:"image_pattern"`
	Enabled       bool    `json:"enabled"`
	WebhookURL    string  `json:"webhook_url"`
	WebhookSecret string  `json:"webhook_secret,omitempty"`
	LastDeployAt  *string `json:"last_deploy_at,omitempty"`
	LastDeploySHA string  `json:"last_deploy_sha,omitempty"`
	// LastError is why the most recent push did not deploy (ADR-283 §6),
	// cleared by the next push that does.
	LastError   string  `json:"last_error,omitempty"`
	LastErrorAt *string `json:"last_error_at,omitempty"`
}

// PostgresAuditEntry is one statement a person ran through an instance tunnel,
// recorded by the instance itself and attributed to the fpcloud identity behind
// the session (ADR-163).
type PostgresAuditEntry struct {
	At        time.Time `json:"at"`
	Role      string    `json:"role"`
	Actor     string    `json:"actor,omitempty"`
	Class     string    `json:"class"`
	Command   string    `json:"command"`
	Object    string    `json:"object,omitempty"`
	Statement string    `json:"statement"`
}

// MeResponse is the response from the /auth/me endpoint.
// AuthConfigResponse is where humans sign in (ADR-132): the issuer, its
// endpoints, and the public clients the platform registered for the CLI and
// the console. The CLI talks to the issuer directly.
type AuthConfigResponse struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	// EndSessionEndpoint ends the person's session at the issuer, so signing
	// out of the console signs them out of the identity provider too.
	EndSessionEndpoint string `json:"end_session_endpoint"`
	CLIClientID        string `json:"cli_client_id"`
	ConsoleClientID    string `json:"console_client_id"`
}

// AuthSecurityResponse is how the caller signs in, as the identity provider
// reports it (ADR-132). MFA is "enrolled", "none" or "unknown" — unknown when
// the platform cannot ask the provider, never rendered as off. Methods is
// every method the person holds, one entry per passkey or security key. Add
// is each kind of method the person may add, with the identity provider's
// page that adds it; the page asks them to sign in first and returns them to
// the console.
type AuthSecurityResponse struct {
	Issuer  string           `json:"issuer"`
	MFA     string           `json:"mfa"`
	Methods []SignInMethod   `json:"methods"`
	Add     []SignInAddition `json:"add"`
}

// SignInMethod is one way a person signs in. Kind is password, passkey, totp,
// security_key, otp_sms, otp_email or external. ID names one passkey or
// security key among several and is empty for every other kind, which a person
// holds at most one of. Removable says whether the platform will remove it:
// never a password or an external sign-in, never the last method a person can
// sign in with, and never the last second factor of a person whose
// organization requires one.
type SignInMethod struct {
	Kind      string `json:"kind"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Removable bool   `json:"removable"`
}

// SignInAddition is a kind of method the person may add, and the identity
// provider's page that adds it.
type SignInAddition struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

// MeResponse answers "who is this credential". It answers for every principal
// the platform issues, which includes a service account: refusing to identify
// an identity the platform created would leave a caller inferring who it is
// from what works (fogpipe/cloud-workspace#802).
//
// Branch on Type, never on which field is populated. The two principals are
// different kinds and neither is a degenerate case of the other, so no
// user-only field is ever filled with something plausible for a machine.
type MeResponse struct {
	// Type is "user" or "serviceAccount".
	Type string `json:"type"`
	// User is set when Type is "user", ServiceAccount when it is
	// "serviceAccount". Exactly one is ever populated.
	User           *User           `json:"user,omitempty"`
	ServiceAccount *ServiceAccount `json:"service_account,omitempty"`
	// Organization answers for both kinds: it is the org whose budget the
	// caller's requests are spent against.
	Organization *Organization `json:"organization"`
}

// Email is the address of whichever principal answered, or "" if neither did.
// DisplayName is its human-readable name, falling back to the address.
//
// These exist so a caller that only wants to say WHO is speaking does not have
// to branch on Type itself. A predicate every consumer must restate identically
// is one that will eventually be restated differently (ADR-137, ADR-166) — and
// the CLI had already got it wrong in the other direction, printing
// `me.User.Name` unguarded, which is a nil dereference for every service
// account (fogpipe/cloud-workspace#802).
func (m *MeResponse) Email() string {
	switch {
	case m == nil:
		return ""
	case m.User != nil:
		return m.User.Email
	case m.ServiceAccount != nil:
		return m.ServiceAccount.Email
	}
	return ""
}

// DisplayName is what to show a person, never empty when Email is not.
func (m *MeResponse) DisplayName() string {
	switch {
	case m == nil:
		return ""
	case m.User != nil && m.User.Name != "":
		return m.User.Name
	case m.ServiceAccount != nil && m.ServiceAccount.DisplayName != "":
		return m.ServiceAccount.DisplayName
	}
	return m.Email()
}

// ServiceAccount represents a service account.
type ServiceAccount struct {
	ID string `json:"id"`
	// Exactly one of ProjectID and OrganizationID is set: a machine identity
	// belongs to a project, or to the organization itself when it outlives
	// every project — a CI suite that creates and destroys its own, a tofu
	// root (fogpipe/cloud-workspace#778).
	ProjectID      string    `json:"project_id,omitempty"`
	OrganizationID string    `json:"organization_id,omitempty"`
	Name           string    `json:"name"`
	DisplayName    string    `json:"display_name"`
	Email          string    `json:"email"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// App is the app this account is the identity of (ADR-283); empty for an
	// account created on its own, for CI or tooling.
	App string `json:"app,omitempty"`
	// Bindings is everything the account holds: its project and organization
	// roles and the resources handed to it (ADR-284). Set on a single read.
	Bindings []*IAMBinding `json:"bindings,omitempty"`
}

// CreateServiceAccountRequest is the request body for creating a service account.
type CreateServiceAccountRequest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
}

// UpdateServiceAccountRequest is the request body for updating a service account's
// mutable cosmetic display name.
type UpdateServiceAccountRequest struct {
	DisplayName string `json:"display_name,omitempty"`
}

// ServiceAccountKey represents a service account key.
type ServiceAccountKey struct {
	ID               string  `json:"id"`
	ServiceAccountID string  `json:"service_account_id"`
	APIKey           string  `json:"api_key,omitempty"`
	Prefix           string  `json:"prefix"`
	CreatedAt        string  `json:"created_at"`
	ExpiresAt        *string `json:"expires_at,omitempty"`
}

// IAMBinding is a role held by a member on a target: an organization, a
// project, or a resource in a project. The role is one of the catalogue's
// (ListRoles): a scope role such as owner, editor or viewer, or a fine role
// such as instance.user, held on its resource or on a scope. A member may
// hold several roles on one target, each its own binding.
type IAMBinding struct {
	ID           string `json:"id"`
	ResourceType string `json:"resource_type"` // organization, project, app, instance, bucket, secret
	ResourceID   string `json:"resource_id"`
	ResourceName string `json:"resource_name"` // what the id names, filled by the server on every read; empty once the resource is gone
	// Resource is `<kind>/<id>` when the binding is held on a resource rather
	// than on the scope the list was read at; empty on a scope's own row.
	Resource string `json:"resource,omitempty"`
	// Inherited marks an organization's row in a project's list: it reaches
	// the project and is managed on the organization.
	Inherited bool `json:"inherited,omitempty"`
	// HeldOn says, in a resource's Access, where a binding that reaches the
	// resource is held: "resource", "owner" (the instance or bucket a secret
	// is the credential of), "project" or "organization". Only a binding held
	// on the resource is revoked there.
	HeldOn     string `json:"held_on,omitempty"`
	Role       string `json:"role"`
	MemberType string `json:"member_type"`
	Member     string `json:"member"`
	CreatedAt  string `json:"created_at"`
}

// RoleCatalog is what GET /api/v1/iam/roles serves: every role with its
// permissions and the kinds of target it is holdable on, and every permission
// with its level. The platform defines the roles; nothing here is a tenant's
// to change.
type RoleCatalog struct {
	Roles       []Role          `json:"roles"`
	Permissions []PermissionDef `json:"permissions"`
}

// Role is one catalogue role: its name, what it carries, and where a binding
// of it may be held (organization, project, app, instance, bucket, secret).
type Role struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Permissions []string `json:"permissions"`
	HoldableOn  []string `json:"holdable_on"`
}

// PermissionDef is one permission, `kind.verb`, with the level the three
// scope roles are derived from: read is in viewer, write in editor as well,
// administrate in owner alone, and a permission with no level is in none of
// them and reaches a holder only through a role that lists it.
type PermissionDef struct {
	Name  string `json:"name"`
	Level string `json:"level,omitempty"`
	What  string `json:"what"`
}

// OrgMember is one person who can reach an organization: every role they
// hold on it, and every role they hold below it, on one of its projects or on
// one resource in it. It is a read over their bindings; a role is granted and
// revoked as a binding, and removing the member removes every one of them.
type OrgMember struct {
	// Email is the address their bindings name: the invitation, and the
	// account once they sign in.
	Email    string `json:"email"`
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	// Status is how far the person has got to signing in: active, invited (an
	// account exists and its setup mail was sent), not_provisioned (no account
	// yet), or unchecked (not read by a provisioning pass yet).
	Status string `json:"status"`
	// Roles are the roles held on the organization itself, the widest scope
	// role first; empty for a person who reaches it only through Holdings.
	Roles []string `json:"roles"`
	// Holdings are the roles held below the organization.
	Holdings []OrgMemberHolding `json:"holdings"`
	// CreatedAt is when their first binding in the organization was written.
	CreatedAt string `json:"created_at"`
}

// OrgMemberHolding is one role a member holds below the organization: on one
// of its projects, or on one resource in it.
type OrgMemberHolding struct {
	Role string `json:"role"`
	// ResourceType is "project" for a role on a project, otherwise the kind of
	// the resource it is held on.
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	ResourceName string `json:"resource_name"`
	// ProjectID and Project name the project the role is held in; empty for
	// one of the organization's own secrets.
	ProjectID string `json:"project_id,omitempty"`
	Project   string `json:"project,omitempty"`
}

// PostgresBackup represents a backup of a managed instance.
type PostgresBackup struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Method    string `json:"method,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	StoppedAt string `json:"stopped_at,omitempty"`
}

// BackupConfig represents the backup configuration for an instance, plus what the
// cluster has actually done with it (Problems).
type BackupConfig struct {
	Enabled                  bool   `json:"enabled"`
	Schedule                 string `json:"schedule"`
	Retention                string `json:"retention"`
	FirstRecoverabilityPoint string `json:"first_recoverability_point,omitempty"`
	// RecoverableTo is the newest point a restore can reach — the ceiling of the
	// window whose floor is FirstRecoverabilityPoint. It is the read time while
	// WAL is reaching the archive, and the moment archiving broke while it is
	// not. Reporting only the floor made a window with a 32h hole in it read as
	// continuous (#896).
	RecoverableTo string `json:"recoverable_to,omitempty"`
	// Archiving reports whether WAL is currently reaching the archive, which is
	// what decides whether RecoverableTo is still advancing or frozen.
	Archiving bool `json:"archiving"`
	// Healthy is the verdict, stated rather than inferred. It used to be derived
	// client-side from len(Problems)==0, which meant an old server, a dropped
	// key and a working instance were the same bytes to a monitor (#896).
	Healthy bool `json:"healthy"`
	// Problems are the reasons this instance's backups are not producing restore
	// points, derived from live cluster state on every read. Always serialised —
	// `[]` when there are none — so absence never has to be read as health.
	Problems []BackupProblem `json:"problems"`
}

// BackupProblem is one reason an instance's backups are not producing restore
// points: a backup wedged mid-run ("backup-stuck"), a newest attempt that failed
// ("backup-failing"), a schedule the operator stopped firing
// ("schedule-overdue"), or one whose cluster is gone ("schedule-orphaned").
type BackupProblem struct {
	Object string `json:"object"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
	Since  string `json:"since,omitempty"`
}

// SetBackupDestinationRequest is what configures an instance's external backup
// target. It is a separate type from BackupDestination on purpose: that one is
// the server's answer and carries fields the server owns (`enabled`, the last
// run), which a write neither sets nor is allowed to send.
type SetBackupDestinationRequest struct {
	Provider        string `json:"provider"` // "aws" | "gcp" | "s3"
	Bucket          string `json:"bucket"`
	Region          string `json:"region,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	FlatLayout      bool   `json:"flat_layout,omitempty"` // skip the <project>/<instance> nesting under prefix
	RoleARN         string `json:"role_arn,omitempty"`
	WIFProvider     string `json:"wif_provider,omitempty"`
	ServiceAccount  string `json:"service_account,omitempty"`
	Audience        string `json:"audience,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`          // s3
	AccessKeyID     string `json:"access_key_id,omitempty"`     // s3
	SecretAccessKey string `json:"secret_access_key,omitempty"` // s3 (write-only)
	Schedule        string `json:"schedule,omitempty"`
}

// UpdateBackupConfigRequest is a change to an instance's backup configuration:
// a nil field keeps the value the instance has, so setting the retention never
// rewrites the schedule. Setting a schedule turns scheduled backups on; an
// empty Schedule or Retention restores the platform's default for it. Separate
// from BackupConfig for the same reason as every other change type: the read
// carries derived state (the recoverability point, the problems) that is the
// server's to report and nobody's to send.
type UpdateBackupConfigRequest struct {
	Enabled   *bool   `json:"enabled,omitempty"`
	Schedule  *string `json:"schedule,omitempty"`
	Retention *string `json:"retention,omitempty"`
}

// BackupDestination is an opt-in, per-instance external backup target (issue #130,
// #394): the customer's own bucket the instance backs up directly to. Two auth
// models — keyless via OIDC federation (provider "aws" RoleARN, "gcp" WIFProvider
// + ServiceAccount), or a static S3 key (provider "s3": Endpoint + AccessKeyID +
// SecretAccessKey) for any S3-compatible store (Cloudflare R2, Backblaze B2,
// Hetzner Object Storage, Garage). SecretAccessKey is write-only — set it, but it
// is never returned; omit on update to keep the stored one.
type BackupDestination struct {
	Provider        string `json:"provider"` // "aws" | "gcp" | "s3"
	Bucket          string `json:"bucket"`
	Region          string `json:"region,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	FlatLayout      bool   `json:"flat_layout,omitempty"` // skip the <project>/<instance> nesting under prefix
	RoleARN         string `json:"role_arn,omitempty"`
	WIFProvider     string `json:"wif_provider,omitempty"`
	ServiceAccount  string `json:"service_account,omitempty"`
	Audience        string `json:"audience,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`          // s3
	AccessKeyID     string `json:"access_key_id,omitempty"`     // s3
	SecretAccessKey string `json:"secret_access_key,omitempty"` // s3 (write-only)
	Schedule        string `json:"schedule,omitempty"`
	Enabled         bool   `json:"enabled"`
	LastRunAt       string `json:"last_run_at,omitempty"`
	LastRunStatus   string `json:"last_run_status,omitempty"`
	Subject         string `json:"subject,omitempty"`
	// Restore is what the platform has proved about this destination's dumps
	// (ADR-160): the drill restores the latest scheduled dump into its scratch
	// copy on the instance's turn. Nil for an on-demand destination, which is
	// not enrolled.
	Restore *DestinationRestore `json:"restore,omitempty"`
}

// DestinationRestore is the external half of the last restore drill on a
// scheduled destination.
type DestinationRestore struct {
	LastRestoredAt string `json:"last_restored_at,omitempty"`
	LastAttemptAt  string `json:"last_attempt_at,omitempty"`
	Error          string `json:"error,omitempty"`
}

// BackupDestinationRun identifies an on-demand external backup that was started.
// The backup runs as an async k8s Job; Status reflects the launch, not completion.
type BackupDestinationRun struct {
	JobName string `json:"job_name"`
	Status  string `json:"status"`
	Subject string `json:"subject"`
}

// RestoreRequest is the request body for restoring an instance from backup.
type RestoreRequest struct {
	PointInTime string `json:"point_in_time,omitempty"`
	TargetName  string `json:"target_name"`
}

// Deployment represents a single deployment event for an application.
type Deployment struct {
	ID    string `json:"id"`
	AppID string `json:"app_id"`
	Image string `json:"image"`
	// Release is the user-named release this deploy published (#471);
	// ResolvedImage the digest-pinned reference it actually ran.
	Release        string   `json:"release,omitempty"`
	ResolvedImage  string   `json:"resolved_image,omitempty"`
	ReleaseCommand []string `json:"release_command,omitempty"`
	Status         string   `json:"status"`
	Trigger        string   `json:"trigger"`
	CommitSHA      string   `json:"commit_sha,omitempty"`
	Message        string   `json:"message,omitempty"`
	StartedAt      string   `json:"started_at"`
	FinishedAt     *string  `json:"finished_at,omitempty"`
	// CreatedBy is the email of the person or service account that made the
	// deployment, as the audit trail records it.
	CreatedBy string `json:"created_by,omitempty"`
	CreatedAt string `json:"created_at"`
}

// SetIAMBindingRequest is the request body for setting an IAM binding.
type SetIAMBindingRequest struct {
	Role       string `json:"role"`
	MemberType string `json:"member_type"`
	Member     string `json:"member"`
	// Resource hands a resource in the scope to the member instead of
	// granting a role on the scope: `<kind>/<id>`, an instance, bucket or
	// secret of the project, or an organization's own secret.
	Resource string `json:"resource,omitempty"`
}

// APIError represents an error response from the API.
// It supports both the new nested format {"error":{"code":"...","message":"..."}}
// and the legacy flat format {"error":"message"}.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

// UnmarshalJSON implements custom JSON unmarshaling to handle both the new
// nested error format and the legacy flat format.
func (e *APIError) UnmarshalJSON(data []byte) error {
	// Try nested format: {"error": {"code": "...", "message": "..."}}
	var nested struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &nested); err == nil && nested.Error.Message != "" {
		e.Code = nested.Error.Code
		e.Message = nested.Error.Message
		return nil
	}

	// Try flat format: {"error": "message"}
	var flat struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &flat); err == nil && flat.Error != "" {
		e.Message = flat.Error
		return nil
	}

	// Try message format: {"message": "..."}
	var msg struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &msg); err == nil && msg.Message != "" {
		e.Message = msg.Message
		return nil
	}

	return fmt.Errorf("unknown error format")
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return e.Code
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// ErrNotFound is a sentinel matched via errors.Is against an *APIError with a 404
// status. It lets callers branch on "the API doesn't know this route/resource".
var ErrNotFound = errors.New("not found")

// ErrClientTooOld is a sentinel matched via errors.Is against an *APIError with
// a 426 status: this client is older than the deployment serves, and no request
// it makes will be answered until it is upgraded. Every other reading of the
// same failure — a bad flag, a malformed body, a missing resource — is wrong,
// which is the whole reason the deployment states a minimum rather than letting
// the request fail on its own terms.
var ErrClientTooOld = errors.New("client too old")

// Is reports whether target is one of this package's sentinels and this error
// carries the matching status, so errors.Is works on responses from do().
func (e *APIError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.StatusCode == http.StatusNotFound
	case ErrClientTooOld:
		return e.StatusCode == http.StatusUpgradeRequired
	}
	return false
}

// Job is a scheduled task within a project (#166): the recipe plus when to run
// it. Either it runs a container image or it sends an HTTP request; referencing
// an app makes it inherit that app's image, config and identity.
type Job struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	AppID       string `json:"app_id,omitempty"`
	AppName     string `json:"app_name,omitempty"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`

	Schedule    string `json:"schedule"`
	Timezone    string `json:"timezone"`
	Concurrency string `json:"concurrency"`
	MaxRetries  int    `json:"max_retries"`
	Timeout     int    `json:"timeout_seconds"`
	KeepRuns    int    `json:"keep_runs"`
	// RetainSucceeded and RetainFailed age out run history per outcome, on top
	// of KeepRuns; 0 means that outcome has no age bound.
	RetainSucceeded int  `json:"retain_succeeded_seconds"`
	RetainFailed    int  `json:"retain_failed_seconds"`
	Suspended       bool `json:"suspended"`

	Target      string            `json:"target"`
	Image       string            `json:"image,omitempty"`
	Command     []string          `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	HTTPURL     string            `json:"http_url,omitempty"`
	HTTPMethod  string            `json:"http_method,omitempty"`
	HTTPHeaders map[string]string `json:"http_headers,omitempty"`
	HTTPBody    string            `json:"http_body,omitempty"`

	LastRun *JobRun `json:"last_run,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// JobRun is one execution of a job — a record, not a declarable resource.
type JobRun struct {
	ID         string     `json:"id"`
	JobID      string     `json:"job_id"`
	RunName    string     `json:"run_name"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DurationMs *int       `json:"duration_ms,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Job target types.
const (
	JobTargetContainer = "container"
	JobTargetHTTP      = "http"
)

// CreateJobRequest is the request body for creating a scheduled job.
type CreateJobRequest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	App         string `json:"app,omitempty"`
	Schedule    string `json:"schedule"`
	Timezone    string `json:"timezone,omitempty"`
	Concurrency string `json:"concurrency,omitempty"`
	MaxRetries  *int   `json:"max_retries,omitempty"`
	Timeout     *int   `json:"timeout_seconds,omitempty"`
	KeepRuns    *int   `json:"keep_runs,omitempty"`

	RetainSucceeded *int `json:"retain_succeeded_seconds,omitempty"`
	RetainFailed    *int `json:"retain_failed_seconds,omitempty"`
	Suspended       bool `json:"suspended,omitempty"`

	Image       string            `json:"image,omitempty"`
	Command     []string          `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	HTTPURL     string            `json:"http_url,omitempty"`
	HTTPMethod  string            `json:"http_method,omitempty"`
	HTTPHeaders map[string]string `json:"http_headers,omitempty"`
	HTTPBody    string            `json:"http_body,omitempty"`
}

// UpdateJobRequest patches a job; a nil field is left unchanged. Identity
// (project, name, app) is immutable.
type UpdateJobRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	Schedule    *string `json:"schedule,omitempty"`
	Timezone    *string `json:"timezone,omitempty"`
	Concurrency *string `json:"concurrency,omitempty"`
	MaxRetries  *int    `json:"max_retries,omitempty"`
	Timeout     *int    `json:"timeout_seconds,omitempty"`
	KeepRuns    *int    `json:"keep_runs,omitempty"`

	RetainSucceeded *int               `json:"retain_succeeded_seconds,omitempty"`
	RetainFailed    *int               `json:"retain_failed_seconds,omitempty"`
	Suspended       *bool              `json:"suspended,omitempty"`
	Image           *string            `json:"image,omitempty"`
	Command         *[]string          `json:"command,omitempty"`
	Args            *[]string          `json:"args,omitempty"`
	HTTPURL         *string            `json:"http_url,omitempty"`
	HTTPMethod      *string            `json:"http_method,omitempty"`
	HTTPHeaders     *map[string]string `json:"http_headers,omitempty"`
	HTTPBody        *string            `json:"http_body,omitempty"`
}

// --- Managed GitHub Actions runners (#418, ADR-064) ---

// Runner is a project's managed GitHub Actions runner: a declaration the
// platform turns into ephemeral pods, one per job, in the project's CI
// namespace. A project has one (fogpipe/cloud-workspace#929); it is addressed
// by the project, not by a name.
type Runner struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`

	GitHubConfigURL string `json:"github_config_url"`
	RunnerGroup     string `json:"runner_group"`
	// Size is what one job gets, from a fixed menu: small, medium or large.
	Size string `json:"size"`
	// MaxRunners is how many jobs run at once. A ceiling, never a cost: a pod
	// exists only while a job runs on it.
	MaxRunners int `json:"max_runners"`

	// Builder is the image builder that runs alongside each job, or nil for a
	// runner that builds nothing (ADR-071). CPU and Memory bound the builder, not
	// the runner — a read always fills them in, so the pod's cost is the sum of
	// two numbers you can see.
	Builder *RunnerBuilder `json:"builder,omitempty"`

	// Services are the containers that run beside the runner for the life of
	// each job pod, reachable on 127.0.0.1 (fogpipe/cloud-workspace#306). They
	// are the platform's answer to a workflow's `services:` block, declared on
	// the runner rather than in the workflow — a job's own `services:` still
	// cannot work, because serving one needs a runner container mode the
	// platform does not run (ADR-064).
	Services []RunnerService `json:"services,omitempty"`

	// Credential is which source the runner authenticates with: platform (the
	// Fogpipe GitHub App), app (your own), or token.
	Credential string `json:"credential"`

	// The private key and the token are write-only and never come back.
	GitHubAppID             string `json:"github_app_id,omitempty"`
	GitHubAppInstallationID string `json:"github_app_installation_id,omitempty"`

	// Labels is what a workflow puts in `runs-on`.
	Labels []string `json:"labels,omitempty"`

	Status         string `json:"status,omitempty"`
	CurrentRunners int    `json:"current_runners,omitempty"`
	// RunningRunners are the runners executing a job and PendingRunners the ones
	// that exist without one — waiting for a pod the ceiling refuses, above all.
	// CurrentRunners is their sum; a control plane that predates the split
	// sends only that (fogpipe/cloud-workspace#120).
	RunningRunners int    `json:"running_runners,omitempty"`
	PendingRunners int    `json:"pending_runners,omitempty"`
	Message        string `json:"message,omitempty"`

	// Problems are failures on the pool's own pods — a runner killed for
	// exceeding its memory above all. They do not make the pool unhealthy: the
	// controller replaces the pod, so Status stays `running` while the job that
	// was on it is the thing that died.
	Problems []StatusProblem `json:"problems,omitempty"`

	// Instances are the pool's live runners, one row each, with the job each
	// is serving — the platform's own answer to "is my pool working?"
	// (fogpipe/cloud-workspace#129).
	Instances []RunnerInstance `json:"instances,omitempty"`
	// Queue is GitHub's view of the pool's demand, read from the pool's own
	// listener: jobs assigned to the pool, jobs running, and so jobs waiting
	// for a runner. Absent when it could not be read — a Problem says why —
	// and never zero in its place (fogpipe/cloud-workspace#146).
	Queue *RunnerQueue `json:"queue,omitempty"`

	// RecentFailures are the runner's pods and containers that ended
	// abnormally in the last 30 days, newest first: an OOM kill, a runner that
	// exited with an error, a pod taken off its node. The platform records each
	// as it happens, so it is here after the pod itself is gone; GitHub reports
	// such a job only as "lost communication with the server".
	RecentFailures []RunnerFailure `json:"recent_failures,omitempty"`

	// Restart is the recycle in progress, when one is: when it was asked for,
	// whether it may kill running jobs, and which runners it is still waiting
	// on (fogpipe/cloud-workspace#145). Absent when none is in progress.
	Restart *RunnerRestart `json:"restart,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RunnerFailure is one abnormal end of a runner pod or one of its
// containers, with the job it was serving.
type RunnerFailure struct {
	At  time.Time `json:"at"`
	Pod string    `json:"pod"`
	// Container is empty for an end of the pod as a whole: preempted for
	// higher-priority work, or evicted.
	Container string `json:"container,omitempty"`
	// Reason is the kubelet's (OOMKilled, Error) or, for a pod, the
	// disruption's (PreemptionByScheduler, TerminationByKubelet, ...).
	Reason string `json:"reason"`
	// ExitCode is absent for an end of the pod as a whole.
	ExitCode      *int   `json:"exit_code,omitempty"`
	MemoryLimit   string `json:"memory_limit,omitempty"`
	Job           string `json:"job,omitempty"`
	Repository    string `json:"repository,omitempty"`
	WorkflowRunID int64  `json:"workflow_run_id,omitempty"`
}

// RunnerInstance is one live runner in a pool. A busy runner names the job it
// serves; an idle one names none.
type RunnerInstance struct {
	Name string `json:"name"`
	// State is starting, idle, busy, or failed.
	State string `json:"state"`
	// Repository (owner/repo) and Job (the job's display name) identify what a
	// busy runner is serving; empty otherwise.
	Repository string `json:"repository,omitempty"`
	Job        string `json:"job,omitempty"`
	// WorkflowRunID is the GitHub Actions run the job belongs to; 0 unless busy.
	WorkflowRunID int64     `json:"workflow_run_id,omitempty"`
	StartedAt     time.Time `json:"started_at"`
}

// RunnerQueue is what GitHub has handed a pool and what has not started yet.
// Waiting is Assigned minus Running: the number that separates a pool that is
// idle from one that cannot schedule, and the one no per-runner row can show.
type RunnerQueue struct {
	Assigned int `json:"assigned"`
	Running  int `json:"running"`
	Waiting  int `json:"waiting"`
	// AsOf is when the listener's figures were read; the metrics store is a
	// scrape behind the listener, and the age is part of the reading.
	AsOf time.Time `json:"as_of"`
}

// RunnerRestart is a pool recycle the platform has accepted and is carrying
// out (ADR-079): every runner is replaced, the listener with them. Draining
// by default — a busy runner finishes its job first, and Waiting names those
// — or at once with Force, which kills what those runners are running.
type RunnerRestart struct {
	RequestedAt time.Time `json:"requested_at"`
	Force       bool      `json:"force"`
	// Waiting are the runners still serving a job the drain is letting finish.
	Waiting []RunnerInstance `json:"waiting,omitempty"`
	// Note is what the last pass of the restart found or could not do.
	Note string `json:"note,omitempty"`
}

// RestartRunnerRequest asks for a pool recycle. Force kills running jobs
// rather than waiting for them.
type RestartRunnerRequest struct {
	Force bool `json:"force"`
}

// CheckRunnerWorkflowsRequest asks which jobs in a workflow can run on this
// project's pools. The caller supplies the text: the platform never fetches
// tenant source, because the question is asked BEFORE the push and a workflow
// read from the repository is one that has already been pushed
// (fogpipe/cloud-workspace#774).
type CheckRunnerWorkflowsRequest struct {
	Workflows []WorkflowSource `json:"workflows"`
}

// WorkflowSource is one workflow file as the caller read it. Path is for
// naming findings back and is never opened by the platform.
type WorkflowSource struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Verdicts a job can carry. Every job gets exactly one, including the ones
// that cannot be decided — a `runs-on` the check cannot resolve is reported as
// undetermined and never as passing.
const (
	// RunnerJobRuns: the label names a pool in this project and the job asks
	// for nothing the pool cannot serve.
	RunnerJobRuns = "runs"
	// RunnerJobQueues: no pool in this project serves the label, so GitHub has
	// nothing to hand the job to and it waits forever. `self-hosted` on its own
	// is the common case — ARC registers a scale set under exactly one label,
	// its own.
	RunnerJobQueues = "queues"
	// RunnerJobRefused: the label matches a pool, and the job declares
	// something the pool cannot serve.
	RunnerJobRefused = "refused"
	// RunnerJobGitHub: a GitHub-hosted label. The job runs, on GitHub's
	// minutes rather than on your pool. Not a fault.
	RunnerJobGitHub = "github"
	// RunnerJobUndetermined: `runs-on` is an expression, so which runner it
	// picks is not knowable from the text.
	RunnerJobUndetermined = "undetermined"
)

// RunnerWorkflowJob is one job's verdict.
type RunnerWorkflowJob struct {
	Workflow string   `json:"workflow"`
	Job      string   `json:"job"`
	RunsOn   []string `json:"runs_on,omitempty"`
	Verdict  string   `json:"verdict"`
	// Reason says what is wrong, in the terms of the thing the platform read:
	// which label matched nothing, or which field the runner cannot serve.
	Reason string `json:"reason,omitempty"`
}

// RunnerWorkflowCheck is the answer. Label is the `runs-on` label the workflows
// were compared against — empty when the project has no runner, so that reads
// as "you have no runner" rather than as a workflow full of errors.
type RunnerWorkflowCheck struct {
	Label string              `json:"label,omitempty"`
	Jobs  []RunnerWorkflowJob `json:"jobs"`
}

// CreateRunnerRequest is the request body for declaring a project's runner.
//
// It names no GitHub scope with the default "platform" credential: the account
// is the one the project connected and proved it controls (#790). GitHubScope
// applies only to a tenant-supplied credential, which carries none of its own,
// and is an organization ("acme") or one repository ("acme/backend") —
// a personal account has only the second (fogpipe/cloud-workspace#972).
type CreateRunnerRequest struct {
	GitHubScope string `json:"github_scope,omitempty"`
	RunnerGroup string `json:"runner_group,omitempty"`
	// Size is small, medium or large; empty takes the platform's default.
	Size       string `json:"size,omitempty"`
	MaxRunners *int   `json:"max_runners,omitempty"`

	// Builder asks for an image builder alongside each job. Omit it for a
	// runner that builds nothing; an empty value takes the platform's defaults.
	Builder *RunnerBuilder `json:"builder,omitempty"`

	// Services are the containers every job gets beside it.
	Services []RunnerService `json:"services,omitempty"`

	// Credential defaults to "platform" — the Fogpipe GitHub App, installed in
	// one click, with nothing else to supply.
	Credential              string `json:"credential,omitempty"`
	GitHubAppID             string `json:"github_app_id,omitempty"`
	GitHubAppInstallationID string `json:"github_app_installation_id,omitempty"`
	GitHubAppPrivateKey     string `json:"github_app_private_key,omitempty"`
	GitHubToken             string `json:"github_token,omitempty"`
}

// UpdateRunnerRequest patches a project's runner; a nil field is left
// unchanged.
type UpdateRunnerRequest struct {
	GitHubScope *string `json:"github_scope,omitempty"`
	RunnerGroup *string `json:"runner_group,omitempty"`
	Size        *string `json:"size,omitempty"`
	MaxRunners  *int    `json:"max_runners,omitempty"`

	Credential              *string `json:"credential,omitempty"`
	GitHubAppID             *string `json:"github_app_id,omitempty"`
	GitHubAppInstallationID *string `json:"github_app_installation_id,omitempty"`
	GitHubAppPrivateKey     *string `json:"github_app_private_key,omitempty"`
	GitHubToken             *string `json:"github_token,omitempty"`

	// Builder replaces the runner's builder whole; NoBuilder removes it. Both are
	// part of this patch rather than an operation of their own because the
	// project's resource caps are checked against the runner and the builder
	// together — split across two requests, neither one can express a change
	// that has to shrink both, and an over-cap pool can never come back under.
	//
	// Two fields because a patch cannot otherwise say "remove": an omitted
	// builder means "leave it alone", and there is no value of Builder that
	// means "there is none". They mirror the CLI's own --builder-* and
	// --no-builder, and setting both is refused.
	Builder   *RunnerBuilder `json:"builder,omitempty"`
	NoBuilder bool           `json:"no_builder,omitempty"`

	// Services replaces the runner's whole service set; an empty non-nil slice
	// removes them all. Replace-in-full rather than per-service operations,
	// because the caps are checked against the pod as a whole and a patch that
	// can only add cannot express a change that has to shrink two containers at
	// once — the same reasoning as Builder above.
	Services *[]RunnerService `json:"services,omitempty"`
}

// RunnerService is a container that runs beside the runner for the life of a
// job pod (fogpipe/cloud-workspace#306).
//
// It is declared on the POOL, not in the workflow, and that is the difference
// worth understanding: GitHub serves a job's own `services:` block by running
// the job in a container, which needs a runner container mode this platform
// does not run (PodSecurity baseline rules out Docker-in-Docker, ADR-064). The
// same capability at a different declaration site — one `postgres` beside every
// job in the pool rather than one per workflow.
//
// Reachable on 127.0.0.1 from the job's steps, on whatever port the image
// listens on; there is no port mapping to declare because there is no network
// boundary between the containers of a pod.
//
// Env is stored and returned as written, and is NOT a secret store. A service
// container exists for one job's lifetime and is reachable from nothing but
// that pod, so what goes here configures a throwaway — which is also how
// GitHub treats `services.*.env`, in plaintext in the repository. A credential
// to anything that outlives the job does not belong here.
type RunnerService struct {
	// Name is the container's name in the pod: DNS-1123, unique within the
	// pool. It names nothing on the network, since the containers share one.
	Name  string            `json:"name"`
	Image string            `json:"image"`
	Env   map[string]string `json:"env,omitempty"`

	// CPU and Memory bound this container alone, following the builder's rule
	// (ADR-071): the service's appetite has nothing to do with the runner's, so
	// one number cannot size both. A read always fills them in, so the pod's
	// cost is a sum of numbers you can see.
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// RunnerBuilder is the rootless image builder a pool runs alongside each job
// (ADR-064), and what it costs (ADR-071).
//
// The runner and the builder are two processes with unrelated appetites — the
// runner's memory follows the workflow's steps, the builder's follows the
// Dockerfile — so the builder carries its own sizing rather than inheriting the
// pool's. An unset field takes the platform's default for a builder, which is
// not the pool's own size.
type RunnerBuilder struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// GitHubConnection is the GitHub account a project has proved it controls
// (#790). Runner pools take their scope from it, so there is no organization to
// name when creating one.
type GitHubConnection struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`

	InstallationID string `json:"installation_id"`
	AccountLogin   string `json:"account_login"`
	AccountType    string `json:"account_type"`
	ConnectedBy    string `json:"connected_by,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GitHubConnectAttempt is the latest outcome of `github connect` for a project,
// decided after the caller has gone: connected, or failed with the reason the
// browser was shown — the install link included (fogpipe/cloud-workspace#307).
type GitHubConnectAttempt struct {
	ProjectID   string    `json:"project_id"`
	AttemptedAt time.Time `json:"attempted_at"`
	AttemptedBy string    `json:"attempted_by,omitempty"`
	Account     string    `json:"account,omitempty"`
	// Outcome is "connected" or "failed".
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// GitHubConnectionStatus is what a project's GitHub connection reads as: the
// binding if there is one, and the latest attempt either way, so "not
// connected" comes with the reason when there is one.
type GitHubConnectionStatus struct {
	Connection  *GitHubConnection     `json:"connection"`
	LastAttempt *GitHubConnectAttempt `json:"last_attempt"`
}

// GitHubConnectStart is where to send someone to install the Fogpipe GitHub App
// and authorize the connection. The URL is single-use in effect: it carries a
// signed, short-lived state naming the project.
type GitHubConnectStart struct {
	URL string `json:"url"`
}

// ProjectStatus is the whole project in one document (GET
// /projects/{id}/status) — every resource kind with its derived status and the
// problems attached to the resource they belong to.
type ProjectStatus struct {
	Project  StatusProject    `json:"project"`
	Apps     []AppStatus      `json:"apps"`
	Postgres []PostgresStatus `json:"postgres"`
	Jobs     []JobStatus      `json:"jobs"`
	Domains  []DomainStatus   `json:"domains"`
	Buckets  []BucketStatus   `json:"buckets"`
	// Runner is the project's CI runner, nil when it has none.
	Runner *RunnerStatus `json:"runner,omitempty"`
	// Registry is what THIS project holds in the registry, as last measured —
	// the project's own share of the org-wide used_registry_bytes above
	// (fogpipe/cloud-workspace#284). Nil when the project has never been
	// measured, which is not the same as holding nothing.
	Registry *RegistryStatus `json:"registry,omitempty"`

	// Unchecked names the checks that could not be run. A report carrying these
	// is incomplete, not clean — never render it as healthy.
	Unchecked []UncheckedStatus `json:"unchecked,omitempty"`

	ObservedAt time.Time `json:"observed_at"`
}

// RegistryStatus is a project's registry storage as the metering pass last
// read it: the number its org is bounded and billed by (ADR-128).
type RegistryStatus struct {
	Bytes      int64     `json:"bytes"`
	MeasuredAt time.Time `json:"measured_at"`
}

// StatusProject is the project itself. Its organization's bound is read on
// the organization, never from a project: the org capacity read and
// fpcloud usage --org-wide.
type StatusProject struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organization_id"`
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Namespace      string `json:"namespace"`
	Status         string `json:"status"`
	Egress         string `json:"egress"`
}

// StatusProblem is one thing wrong with one resource, in the same shape
// whatever kind it belongs to.
type StatusProblem struct {
	Reason string `json:"reason"`
	// Class is ProblemFault or ProblemWaiting, set by the server so that no
	// client ranks a reason itself.
	Class  string `json:"class"`
	Detail string `json:"detail,omitempty"`
	Count  int32  `json:"count,omitempty"`
	Since  string `json:"since,omitempty"`
}

// The two classes of problem. A fault is something that failed. Waiting is
// nothing having failed and the next step being the tenant's: a DNS record to
// publish, a certificate authority that cannot reach the host yet.
const (
	ProblemFault   = "fault"
	ProblemWaiting = "waiting"
)

// UncheckedStatus is a check that did not run, and why. Kind and ID name the
// one resource the check was about, when it was about one: ID is the
// resource's id, or a domain's hostname. Both empty for a check over the
// whole project.
type UncheckedStatus struct {
	Check string `json:"check"`
	Error string `json:"error"`
	Kind  string `json:"kind,omitempty"`
	ID    string `json:"id,omitempty"`
}

// AppStatus is one app: what it should be running, what it is running, and what
// is wrong with it.
type AppStatus struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Image   string `json:"image,omitempty"`
	Release string `json:"release,omitempty"`
	URL     string `json:"url,omitempty"`
	Status  string `json:"status"`
	// Desired is the count the cluster is converging on right now (the
	// autoscaler's when the bounds differ), Ready what it reports serving;
	// MinScale and MaxScale are the bounds it moves between.
	Desired  int32 `json:"desired"`
	Ready    int32 `json:"ready"`
	MinScale int32 `json:"min_scale"`
	MaxScale int32 `json:"max_scale"`
	// AsleepSince is set while the app sleeps: it runs no pod by choice, with
	// min_scale 0, and wakes on its host's next request. Status reads `asleep`,
	// unless the organization is suspended, when it reads `suspended`: the app
	// is held at zero and recorded asleep only so that it wakes on resume.
	AsleepSince *time.Time `json:"asleep_since,omitempty"`
	// RunningImage and RunningRelease are what the app's newest ready pod runs, which
	// differs from Image/Release above while a deploy is in flight. Empty when no pod
	// is ready, or when the pods could not be read.
	RunningImage   string `json:"running_image,omitempty"`
	RunningRelease string `json:"running_release,omitempty"`
	// Rollout is present only while the app is mid-deploy — its presence is the
	// answer to "is this changing right now".
	Rollout *RolloutStatus `json:"rollout,omitempty"`
	// Pods is the app's population by state: running, coming up, going away.
	Pods *PodPhases `json:"pods,omitempty"`
	// Config is how much configuration the app carries — counts, never values.
	Config *ConfigCount `json:"config,omitempty"`
	// Load is what the app's pods actually used over the window the caller
	// asked for, beside the limit each pod is held to. Present only when the
	// document was read with a load window; absent otherwise, and absent with
	// "load" among Unchecked when the store could not answer.
	Load *Load `json:"load,omitempty"`
	// HTTP is what the edge served the app over the same window, present with
	// Load; absent with "http" among Unchecked when no source answered.
	HTTP     *HTTPLoad       `json:"http,omitempty"`
	Problems []StatusProblem `json:"problems,omitempty"`
}

// HTTPLoad is what the edge served an app or a website over a load window:
// requests by status, how long the app and the edge took at p50, p95 and p99,
// and bytes each way. Window and Step are the load read's; Covered is how
// much of the window this source holds.
//
// Unmeasured names why the edge cannot see the resource: "worker" (it serves
// nothing). The figures are then absent, never zero.
type HTTPLoad struct {
	Window     string `json:"window"`
	Step       string `json:"step"`
	Covered    string `json:"covered,omitempty"`
	Unmeasured string `json:"unmeasured,omitempty"`
	// Requests is present whenever the resource is measured, a zero total
	// included: over a covered window that is no request served.
	Requests *HTTPStatusCounts `json:"requests,omitempty"`
	// AppTime is how long the app took to answer; EdgeTime is the whole
	// request at the edge. Absent when no request was timed; a WebSocket
	// upgrade is never timed.
	AppTime  *HTTPLatency `json:"app_time,omitempty"`
	EdgeTime *HTTPLatency `json:"edge_time,omitempty"`
	Bytes    *HTTPBytes   `json:"bytes,omitempty"`
	// Series is the reading over the window, oldest first, one point per
	// SeriesStep, at the load series' steps, present only when asked for
	// (LoadQuery.Series).
	SeriesStep string      `json:"series_step,omitempty"`
	Series     []HTTPPoint `json:"series,omitempty"`
}

// HTTPStatusCounts is requests by status class, with 500 apart from 502, 503
// and 504, which can be the edge failing to reach the app rather than the app
// failing.
type HTTPStatusCounts struct {
	Total int64 `json:"total"`
	C1xx  int64 `json:"class_1xx"`
	C2xx  int64 `json:"class_2xx"`
	C3xx  int64 `json:"class_3xx"`
	C4xx  int64 `json:"class_4xx"`
	C5xx  int64 `json:"class_5xx"`
	S500  int64 `json:"status_500"`
	S502  int64 `json:"status_502"`
	S503  int64 `json:"status_503"`
	S504  int64 `json:"status_504"`
}

// HTTPLatency is a latency's percentiles.
type HTTPLatency struct {
	P50 HTTPQuantile `json:"p50"`
	P95 HTTPQuantile `json:"p95"`
	P99 HTTPQuantile `json:"p99"`
}

// HTTPQuantile is one percentile in milliseconds. Above says it is past the
// edge's top bucket: Ms is then that bound, and the latency is only known to
// be above it, so it is never shown as the latency itself.
type HTTPQuantile struct {
	Ms    float64 `json:"ms"`
	Above bool    `json:"above,omitempty"`
}

// HTTPBytes is what came in and went out, headers included.
type HTTPBytes struct {
	Request  int64 `json:"request"`
	Response int64 `json:"response"`
}

// HTTPPoint is one step of an HTTP series. Over an uncovered step every
// figure is absent.
type HTTPPoint struct {
	Start    time.Time         `json:"start"`
	Covered  bool              `json:"covered"`
	Requests *HTTPStatusCounts `json:"requests,omitempty"`
	AppTime  *HTTPLatency      `json:"app_time,omitempty"`
	EdgeTime *HTTPLatency      `json:"edge_time,omitempty"`
	Bytes    *HTTPBytes        `json:"bytes,omitempty"`
}

// ConfigCount is how many config values an app holds, and how many are secret.
type ConfigCount struct {
	Values  int `json:"values"`
	Secrets int `json:"secrets"`
}

// Load is a resource's measured use over Window, per replica — an app's pods
// or an instance's primary and standby; the limit is per pod, so the average and the
// peak are too.
//
// Step is the resolution the window was read at: a minute up to a day, read
// from the metrics store; an hour beyond that, read from the hourly record
// the platform keeps. Covered is how much of the window the answer is
// actually over — shorter than Window when the record does not reach that far
// back, and stated rather than assumed so a week asked of three days of data
// never reads as a week.
//
// A nil axis is a measured nothing: no pod of the app produced a sample in the
// window, which is what an app with no running pod looks like. It is not
// the store failing to answer — that is reported as an unchecked "load", and
// the whole Load is absent.
type Load struct {
	Window  string `json:"window"`
	Step    string `json:"step"`
	Covered string `json:"covered"`
	// Percentile is the level Pct on each axis was read at, zero when none was
	// asked for.
	Percentile int       `json:"percentile,omitempty"`
	CPU        *LoadAxis `json:"cpu,omitempty"`
	Memory     *LoadAxis `json:"memory,omitempty"`
	// Suggest is the limit the platform would set from this reading, present
	// only when asked for (LoadQuery.Suggest) and only when it stands: the
	// source covered the whole window, both axes were read, and the window is
	// at least a day. Cpu is sized from the percentile (the peak when none
	// was asked for) with headroom; memory from the peak, since an
	// out-of-memory kill happens at the maximum.
	Suggest *LoadSuggestion `json:"suggest,omitempty"`
	// Series is the reading over the window, oldest first, one point per
	// SeriesStep, present only when asked for (LoadQuery.Series). The step is
	// sized to the window: a minute up to an hour, then 5 minutes, 15 minutes,
	// an hour, 6 hours and a day (ADR-282), so a chart holds a few hundred
	// points at most; each point's peak keeps a spike shorter than its step.
	SeriesStep string      `json:"series_step,omitempty"`
	Series     []LoadPoint `json:"series,omitempty"`
}

// LoadPoint is one step of a load series, from Start for one SeriesStep.
// Covered says whether the source holds that step at all. Over a covered step
// an absent axis is one no pod of the resource ran in, which is idle; over an
// uncovered one there is no reading, and both axes are absent.
type LoadPoint struct {
	Start   time.Time      `json:"start"`
	Covered bool           `json:"covered"`
	CPU     *LoadPointAxis `json:"cpu,omitempty"`
	Memory  *LoadPointAxis `json:"memory,omitempty"`
}

// LoadPointAxis is one axis over one step: the average over every replica and
// the busiest replica's peak, in millicores or bytes as on LoadAxis.
type LoadPointAxis struct {
	Avg  int64 `json:"avg"`
	Peak int64 `json:"peak"`
}

// LoadSuggestion is a limit per axis, spelled as a limit is declared.
type LoadSuggestion struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

// LoadAxis is one axis of an app's load over the window: the average, the
// requested percentile, the peak, and the limit the app declared. CPU is in
// millicores, memory in bytes. Pct is present only when a percentile was asked
// for; Limit is zero when the app's declared limit could not be read.
//
// The average is over every replica; the percentile and the peak are the
// busiest replica's, since the limit is what one pod is held to.
type LoadAxis struct {
	Avg   int64 `json:"avg"`
	Pct   int64 `json:"pct,omitempty"`
	Peak  int64 `json:"peak"`
	Limit int64 `json:"limit,omitempty"`
}

// LoadQuery asks the status document for each app's measured use. The zero
// value asks for none. Window is spelled the way Prometheus reads one — 30m,
// 6h, 3d, 2w — five minutes to a year; Percentile, 1 to 99, adds that level
// on each axis.
type LoadQuery struct {
	Window     string `query:"load"`
	Percentile int    `query:"percentile"`
	// Suggest asks for the limit each reading argues for.
	Suggest bool `query:"suggest"`
	// Series asks for each reading's points over the window (Load.Series).
	Series bool `query:"series"`
}

// PodPhases is how many of an app's pods are running, starting and terminating,
// and how long each has been in that state.
type PodPhases struct {
	Running     int32 `json:"running"`
	Starting    int32 `json:"starting"`
	Terminating int32 `json:"terminating"`
	// RunningSeconds is the age of the oldest running pod — how long this
	// version has actually been serving.
	RunningSeconds     int64 `json:"running_seconds,omitempty"`
	StartingSeconds    int64 `json:"starting_seconds,omitempty"`
	TerminatingSeconds int64 `json:"terminating_seconds,omitempty"`
}

// RolloutStatus is an app mid-deploy: how many replicas are on the new template,
// how many exist in total (old ones included), and what it is waiting for.
type RolloutStatus struct {
	Desired   int32  `json:"desired"`
	Updated   int32  `json:"updated"`
	Total     int32  `json:"total"`
	Available int32  `json:"available"`
	Reason    string `json:"reason"`
}

// PostgresStatus is one managed instance and the state of its restore points.
type PostgresStatus struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
	Status  string `json:"status"`
	Pooler  bool   `json:"pooler"`
	// Load is what the instance's primary and standby actually used over the window
	// the caller asked for, as for an app.
	Load     *Load           `json:"load,omitempty"`
	Problems []StatusProblem `json:"problems,omitempty"`
}

// JobStatus is one scheduled job and its most recent run.
type JobStatus struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Schedule  string        `json:"schedule"`
	Timezone  string        `json:"timezone,omitempty"`
	Target    string        `json:"target"`
	Suspended bool          `json:"suspended"`
	LastRun   *JobRunStatus `json:"last_run,omitempty"`
	// Problems is what is wrong with the job's most recent run: it failed, or
	// it is waiting on a pod that cannot start.
	Problems []StatusProblem `json:"problems,omitempty"`
}

// JobRunStatus is the outcome of one run, trimmed to what a status line shows.
type JobRunStatus struct {
	Status     string     `json:"status"`
	Trigger    string     `json:"trigger,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DurationMs *int       `json:"duration_ms,omitempty"`
}

// DomainStatus is one hostname the project serves — the app's own platform host
// included, not only custom ones.
type DomainStatus struct {
	Domain string `json:"domain"`
	// ProjectID is the project the hostname belongs to.
	ProjectID string `json:"project_id"`
	// Source is "custom" for a hostname someone attached, "platform" for the one
	// the app was given.
	Source    string `json:"source"`
	Mode      string `json:"mode,omitempty"`
	Status    string `json:"status"`
	TLSStatus string `json:"tls_status,omitempty"`
	// TLSReason and TLSNextAttempt say what is in the certificate's way while
	// an issuance or a renewal fails, as on Domain; empty when nothing is.
	TLSReason      string          `json:"tls_reason,omitempty"`
	TLSNextAttempt *time.Time      `json:"tls_next_attempt,omitempty"`
	Owner          string          `json:"owner,omitempty"`
	OwnerKind      string          `json:"owner_kind,omitempty"`
	Problems       []StatusProblem `json:"problems,omitempty"`
}

// BucketStatus is one managed bucket, and whether it serves a website.
type BucketStatus struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	WebsiteEnabled bool   `json:"website_enabled"`
	PublicRead     bool   `json:"public_read"`
	URL            string `json:"url,omitempty"`
	UsedBytes      *int64 `json:"used_bytes,omitempty"`
	ObjectCount    *int64 `json:"object_count,omitempty"`
	// HTTP is what the edge served the website over a load window, on a
	// bucket serving one.
	HTTP *HTTPLoad `json:"http,omitempty"`
}

// RunnerStatus is the project's CI runner and how many runners are alive in it.
type RunnerStatus struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Size           string `json:"size"`
	CurrentRunners int    `json:"current_runners"`
	MaxRunners     int    `json:"max_runners"`
	Message        string `json:"message,omitempty"`
	// Problems is every problem the runner's own read carries: a registration
	// that failed, a pod that cannot start, a read that could not be made.
	Problems []StatusProblem `json:"problems,omitempty"`
	// RunningRunners are the runners executing a job and PendingRunners the
	// ones that exist as objects but are not — unschedulable, most often
	// because the org's ceiling cannot hold them. CurrentRunners is their sum,
	// and the two states call for opposite responses, so a single count cannot
	// stand for both (fogpipe/cloud-workspace#120). Both zero means a control
	// plane that predates the split, or a genuinely empty pool; the sum is what
	// renders then.
	RunningRunners int `json:"running_runners,omitempty"`
	PendingRunners int `json:"pending_runners,omitempty"`
	// WaitingJobs is how many jobs GitHub has assigned the pool that no runner
	// has started; nil when the queue could not be read, which Problems says.
	WaitingJobs *int `json:"waiting_jobs,omitempty"`
}

// PostgresSubscription is a managed instance subscribing to a publication on
// somebody else's Postgres — the near-zero-downtime way onto the platform
// (ADR-172). Schema is not replicated, so the subscriber must already have the
// tables: a migration is schema first, then this.
type DatabaseSubscription struct {
	Name        string `json:"name"`
	PostgresID  string `json:"postgres_id"`
	Database    string `json:"database,omitempty"`
	Publication string `json:"publication"`
	// PublicationDBName is the database the publication lives in on the source,
	// when that is not the one the connection names.
	PublicationDBName string                     `json:"publication_dbname,omitempty"`
	Source            DatabaseSubscriptionSource `json:"source"`
	Parameters        map[string]string          `json:"parameters,omitempty"`
	// Applied is the operand's answer to one question and one only: did
	// `CREATE SUBSCRIPTION` run. It stays true forever on a subscription that
	// has since died, so it is never read as liveness — Health is.
	Applied bool   `json:"applied"`
	Message string `json:"message,omitempty"`
	// Health is what the subscriber's own catalog says, which is the only
	// place the answer exists.
	Health    DatabaseSubscriptionHealth `json:"health"`
	CreatedAt time.Time                  `json:"created_at"`
}

// PostgresSubscriptionSource is where a subscription reads from. The password
// is not here and never is: it is given once, on the request that declares the
// subscription, and lives only in the Secret the platform writes for it.
type DatabaseSubscriptionSource struct {
	Host    string `json:"host"`
	Port    int32  `json:"port"`
	User    string `json:"user"`
	DBName  string `json:"dbname"`
	SSLMode string `json:"sslmode"`
}

// Subscription health states. State is always one of these and never empty — a
// health field that can be absent is one a caller reads as healthy.
const (
	// SubscriptionReplicating: the apply worker is connected and running.
	SubscriptionReplicating = "replicating"
	// SubscriptionDown: the subscriber says it is not replicating, and Reason
	// says which way — disabled, no worker, or gone from the catalog entirely.
	SubscriptionDown = "down"
	// SubscriptionUnknown: nobody could ask. Unreadable says why. This is not
	// a synonym for down, and the difference is the whole point of reading
	// health from Postgres rather than from the Kubernetes resource.
	SubscriptionUnknown = "unknown"
)

// PostgresSubscriptionHealth is read from `pg_stat_subscription` and
// `pg_stat_subscription_stats` on the subscriber itself.
type DatabaseSubscriptionHealth struct {
	State string `json:"state"`
	// Reason names why a subscription is down.
	Reason string `json:"reason,omitempty"`
	// Unreadable says why the platform could not ask, and is set only with
	// state "unknown".
	Unreadable string `json:"unreadable,omitempty"`
	// ApplyLagBytes is WAL received from the source but not yet confirmed
	// applied. Nil when the subscriber has no position to compare, which is
	// not the same as zero lag.
	ApplyLagBytes *int64     `json:"apply_lag_bytes,omitempty"`
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
	ApplyErrors   *int64     `json:"apply_errors,omitempty"`
	SyncErrors    *int64     `json:"sync_errors,omitempty"`
}

// CreatePostgresSubscriptionRequest declares a subscription on a managed
// instance.
//
// Password is write-only: it is sent here, written into a Secret the platform
// owns and names, and never returned by any read. The platform stores no copy.
type CreateDatabaseSubscriptionRequest struct {
	Name              string `json:"name"`
	Database          string `json:"database,omitempty"`
	Publication       string `json:"publication"`
	PublicationDBName string `json:"publication_dbname,omitempty"`
	Host              string `json:"host"`
	Port              int32  `json:"port,omitempty"`
	User              string `json:"user"`
	DBName            string `json:"dbname"`
	SSLMode           string `json:"sslmode,omitempty"`
	Password          string `json:"password"`
	// Parameters are `CREATE SUBSCRIPTION … WITH (…)` options. The API
	// allowlists them; anything outside the migration-relevant set is refused
	// rather than passed through.
	Parameters map[string]string `json:"parameters,omitempty"`
}

// Template is one entry of the curated app catalog (ADR-235): a self-hosted
// app deployed in one click as an app, a managed instance and a bucket the
// tenant then owns outright. Image is the platform's mirror of Upstream, the
// reference the app is created with; Version is its tag and the release name
// of every deploy made from it.
type Template struct {
	Name      string            `json:"name"`
	Summary   string            `json:"summary"`
	Licence   string            `json:"licence"`
	Homepage  string            `json:"homepage"`
	Upstream  TemplateUpstream  `json:"upstream"`
	Version   string            `json:"version"`
	Image     string            `json:"image"`
	Port      int               `json:"port"`
	Resources TemplateResources `json:"resources"`
	Command   []string          `json:"command"`
	Env       map[string]string `json:"env"`
	Secrets   []string          `json:"secrets"`
	Inputs    []TemplateInput   `json:"inputs"`
	Needs     TemplateNeeds     `json:"needs"`
	Reserved  map[string]string `json:"reserved"`              // what the deployment holds while it runs, per hour, by metered resource type in that type's billing unit (cores, GiB): the most it is billed an hour; bucket and backup storage are billed by use and absent
	Floor     map[string]string `json:"floor"`                 // the least the deployment is billed an hour while it runs, keyed as Reserved: CPU on apps and instances at a tenth of its reservation while CPU is billed on use, every other type at its reservation
	RunAsUser *int64            `json:"run_as_user,omitempty"` // the uid the app is created to run as, pinned non-root, where the image itself declares no user; absent when the image's own user is what runs
	Probes    *ProbeOverrides   `json:"probes,omitempty"`      // the probes the app is created with
	Notes     string            `json:"notes"`                 // what a person does after the deploy: the first sign-in, a setting the app only takes in its own UI
}

// TemplateUpstream is the source image a template's mirror was copied from,
// pinned to the digest it was reviewed at.
type TemplateUpstream struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

// TemplateResources is the size a template's app is created with.
type TemplateResources struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

// TemplateInput is one value a person supplies when deploying a template. Key
// is the env var it lands in; Type is "string", "email" or "secret", and a
// secret lands in the app's secret config.
type TemplateInput struct {
	Key      string `json:"key"`
	Prompt   string `json:"prompt"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Default  string `json:"default"`
}

// TemplateNeeds is what a template creates beside its app: a managed instance
// and a bucket, whose connection values are seeded into the app's env.
type TemplateNeeds struct {
	Postgres *TemplatePostgres `json:"postgres,omitempty"`
	Bucket   *TemplateBucket   `json:"bucket,omitempty"`
}

// TemplatePostgres is the managed Postgres a template needs, and the size it
// is created at. Its replica runs at the same size and is included.
type TemplatePostgres struct {
	Engine  string `json:"engine"`
	Version string `json:"version"`
	CPU     string `json:"cpu"`
	Memory  string `json:"memory"`
	Storage string `json:"storage"`
}

// TemplateBucket is the bucket a template needs.
type TemplateBucket struct {
	PublicRead bool `json:"public_read"`
}

// InstantiateTemplateRequest deploys a template into a project: Name is the
// app's name (the instance is <name>-db and the bucket <name>), Inputs answers
// the template's inputs by key.
type InstantiateTemplateRequest struct {
	Name   string            `json:"name"`
	Inputs map[string]string `json:"inputs,omitempty"`
}

// TemplateDeployment is what deploying a template made: the app, and beside it
// whatever the entry needed, each named as the server named it, so a caller
// reads the names rather than rebuilding them.
type TemplateDeployment struct {
	App
	Created TemplateCreated `json:"created"`
}

// TemplateCreated names what a template deploy made beside the app: a
// instance and a bucket when the entry needs them, and the secrets it
// generated, which belong to the app.
type TemplateCreated struct {
	Postgres *CreatedResource  `json:"postgres,omitempty"`
	Bucket   *CreatedResource  `json:"bucket,omitempty"`
	Secrets  []CreatedResource `json:"secrets"`
}

// CreatedResource names one resource a request made.
type CreatedResource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ExecControl is the text frame of an exec session (`DialAppExec`). Binary
// frames carry the streams — the caller's stdin one way, the container's
// output the other — and a text frame carries the two things a stream cannot
// say about itself: that the caller's input has ended, and how the command
// did.
type ExecControl struct {
	// StdinEOF is sent by the caller once its stdin has no more input. The
	// server closes the command's stdin and the session stays open until the
	// command ends; it is the one frame a caller sends that is not input.
	StdinEOF bool `json:"stdin_eof,omitempty"`
	// ExitCode is sent by the server once the command has ended, before it
	// closes the session. A session closed without one ended before the
	// command did.
	ExitCode *int `json:"exit_code,omitempty"`
	// Error is sent by the server instead of ExitCode when the command could
	// not be run or the stream to it broke.
	Error string `json:"error,omitempty"`
}

// Firewall is a project's ordered access list for what the edge serves: rules
// evaluated first match wins in priority order, lower first, then the default
// action. It is attached to an app or to a bucket's website and applies to
// every host the edge serves for that target. It covers requests entering
// through the edge and nothing else: not calls between apps, and not outbound
// traffic.
type Firewall struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Revision counts the firewall's content: every change to the default
	// action or the rules stores the next one. A target reports the revision
	// the edge enforces on it as AppliedRevision.
	Revision      int            `json:"revision"`
	DefaultAction string         `json:"default_action"` // "allow" or "deny"
	Rules         []FirewallRule `json:"rules"`
	// Targets is every app and website the firewall is attached to.
	Targets []FirewallTarget `json:"targets"`
	// Findings are warnings about a firewall that is valid and enforced as
	// written: a rule no request can reach, a default of deny with no IPv6
	// source. On a create, an update and a single read. The answer to an
	// update or a rollback also carries one with code "denies_caller" when the
	// firewall as it is now stored denies the address the request came from.
	Findings  []FirewallFinding `json:"findings,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// FirewallRule is one access rule. Priority is unique within a firewall and
// is the rule's identifier; a rule that is not Enabled is kept and never
// evaluated.
type FirewallRule struct {
	Priority    int           `json:"priority"`
	Action      string        `json:"action"` // "allow" or "deny"
	Description string        `json:"description"`
	Enabled     bool          `json:"enabled"`
	Match       FirewallMatch `json:"match"`
}

// FirewallMatch is what a rule matches on. Sources are client address ranges
// as CIDRs, IPv4 or IPv6; a bare address is the one-address range.
type FirewallMatch struct {
	Sources []string `json:"sources"`
}

// FirewallRuleRequest is a rule as it is sent. Enabled left out is true.
type FirewallRuleRequest struct {
	Priority    int           `json:"priority"`
	Action      string        `json:"action"`
	Description string        `json:"description,omitempty"`
	Enabled     *bool         `json:"enabled,omitempty"`
	Match       FirewallMatch `json:"match"`
}

// FirewallFinding is one warning about a firewall. Field is the path it is
// about, as "rules[2]" or "default_action", and empty when the finding is
// about the firewall as a whole.
type FirewallFinding struct {
	Code    string `json:"code"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

// FirewallTarget is one app or website a firewall is attached to, with what
// the edge enforces there.
type FirewallTarget struct {
	Type string `json:"type"` // "app" or "bucket"
	ID   string `json:"id"`
	Name string `json:"name"`
	// AppliedRevision is the revision every route of the target enforces; 0
	// until the first one is.
	AppliedRevision int    `json:"applied_revision"`
	Status          string `json:"status"` // "pending", "applied" or "failed"
	Message         string `json:"message,omitempty"`
	// RefusedLastDay is how many requests to the target its firewall, or the
	// platform's own block list, refused over the last day. On a single read
	// only; absent when it could not be counted, and RefusedUnchecked then
	// says why.
	RefusedLastDay   *int64 `json:"refused_last_day,omitempty"`
	RefusedUnchecked string `json:"refused_unchecked,omitempty"`
}

// FirewallRef is a target's own view of its firewall: which one, its current
// revision, and the revision the edge enforces on the target. A change is in
// force once AppliedRevision equals Revision and Status is "applied". While a
// detached firewall is still being taken off the edge, ID is empty and Status
// is "pending".
//
// Findings is set on the answer to an attach alone: a warning with code
// "denies_caller" when the firewall just attached denies the address the
// request came from.
type FirewallRef struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Revision        int    `json:"revision"`
	AppliedRevision int    `json:"applied_revision"`
	Status          string `json:"status"` // "pending", "applied" or "failed"
	Message         string `json:"message,omitempty"`

	Findings []FirewallFinding `json:"findings,omitempty"`
}

// FirewallRevision is one stored revision of a firewall's content, rules
// included. GetFirewallRevision reads it.
type FirewallRevision struct {
	Revision      int            `json:"revision"`
	DefaultAction string         `json:"default_action"`
	Rules         []FirewallRule `json:"rules"`
	CreatedAt     time.Time      `json:"created_at"`
	CreatedBy     string         `json:"created_by,omitempty"`
}

// FirewallRevisionSummary is one stored revision as ListFirewallRevisions
// carries it: everything but the rules, counted in RuleCount.
type FirewallRevisionSummary struct {
	Revision      int       `json:"revision"`
	DefaultAction string    `json:"default_action"`
	RuleCount     int       `json:"rule_count"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by,omitempty"`
}

// FirewallDecision is what happens to a request from one client address on a
// target the firewall is attached to: the action, and the rule that matched.
// Operator is true when the platform's own deny list decided, before any rule
// of the firewall was read: the action is then "deny", Rule is nil, and no
// change to the firewall admits the address. With Rule nil and Operator
// false, the firewall's default action decided.
type FirewallDecision struct {
	Address  string        `json:"address"`
	Action   string        `json:"action"`
	Rule     *FirewallRule `json:"rule,omitempty"`
	Operator bool          `json:"operator,omitempty"`
}

// CreateFirewallRuleRequest is one new rule, at Priority. Enabled left out
// is true. IfRevision is the condition UpdateFirewallRequest describes; zero
// writes on no condition, which is right for a rule, since the write touches
// no other.
type CreateFirewallRuleRequest struct {
	Priority    int           `json:"priority"`
	Action      string        `json:"action"`
	Description string        `json:"description,omitempty"`
	Enabled     *bool         `json:"enabled,omitempty"`
	Match       FirewallMatch `json:"match"`
	IfRevision  int           `json:"if_revision,omitempty"`
}

// UpdateFirewallRuleRequest changes one rule, the one at the priority
// UpdateFirewallRule names. Each field left nil keeps the rule's own, so a
// caller sends only what it changes; an empty Description clears it. Priority
// moves the rule there. Match replaces the rule's sources in full. IfRevision
// is the condition UpdateFirewallRequest describes.
type UpdateFirewallRuleRequest struct {
	Priority    *int           `json:"priority,omitempty"`
	Action      *string        `json:"action,omitempty"`
	Description *string        `json:"description,omitempty"`
	Enabled     *bool          `json:"enabled,omitempty"`
	Match       *FirewallMatch `json:"match,omitempty"`
	IfRevision  int            `json:"if_revision,omitempty"`
}

// CreateFirewallRequest creates a firewall in a project. DefaultAction left
// out is "allow", so a firewall with no rules changes nothing.
type CreateFirewallRequest struct {
	Name          string                `json:"name"`
	Description   string                `json:"description,omitempty"`
	DefaultAction string                `json:"default_action,omitempty"`
	Rules         []FirewallRuleRequest `json:"rules"`
}

// UpdateFirewallRequest replaces a firewall's description, default action and
// rules in full.
//
// IfRevision makes the write conditional: it is refused with a 409 (code
// FIREWALL_REVISION_CONFLICT) unless the firewall is still at that revision.
// A caller that reads a firewall, changes part of it and writes it all back
// sets it to the revision it read, so an edit made in between is not
// overwritten. Zero writes unconditionally, which is right for a caller whose
// own copy is the whole intended state. A caller changing one rule uses
// CreateFirewallRule, UpdateFirewallRule or DeleteFirewallRule, which read
// nothing first.
type UpdateFirewallRequest struct {
	Description   string                `json:"description,omitempty"`
	DefaultAction string                `json:"default_action,omitempty"`
	Rules         []FirewallRuleRequest `json:"rules"`
	IfRevision    int                   `json:"if_revision,omitempty"`
}

// RollbackFirewallRequest re-applies an earlier revision's content as a new
// revision. IfRevision is the condition UpdateFirewallRequest describes.
type RollbackFirewallRequest struct {
	Revision   int `json:"revision"`
	IfRevision int `json:"if_revision,omitempty"`
}

// TestFirewallRequest asks what a firewall does with one client address.
type TestFirewallRequest struct {
	Address string `json:"address"`
}

// AttachFirewallRequest attaches a firewall, named by id or by its name in
// the target's project, to an app or a website.
type AttachFirewallRequest struct {
	Firewall string `json:"firewall"`
}

type PostgresDatabase struct {
	Name      string            `json:"name"`
	Owner     string            `json:"owner"`
	Status    string            `json:"status"`
	CreatedAt time.Time         `json:"created_at"`
	Secrets   map[string]string `json:"secrets,omitempty"`
	UsedBy    []string          `json:"used_by,omitempty"`
}

type CreatePostgresDatabaseRequest struct {
	Name string `json:"name"`
}
