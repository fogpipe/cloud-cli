package cli

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/fogpipe/cloud-cli/pkg/client"
	"github.com/spf13/cobra"
)

var billingCmd = &cobra.Command{
	Use:   "billing",
	Short: "See what your organization is spending",
	Long: `Cost, invoices, and who is allowed to see them.

Billing access is a SEPARATE permission from the one that lets you read a
project. Being an organization owner does not grant it — someone with
billing.admin has to give you billing.viewer or billing.admin first. A
project's own cost (` + "`fpcloud billing cost --project`" + `) and its metered
quantities (` + "`fpcloud usage`" + `) stay readable to anyone who can read the
project.`,
}

var billingCostCmd = &cobra.Command{
	Use:   "cost",
	Short: "Show what your organization or a project cost",
	Long: `Show what the organization, or one project, cost over a period.

Computed from metered usage at your rates, not an invoice: the default period is
the month in progress, so the number grows every hour. It says the hour it is
metered through: an hour is metered about 50 minutes after it ends, so a
resource created since has no usage in it yet. Amounts are shown to the
cent; the invoice rounds once per line and is the bill.

--group-by takes up to one of project, resource and type (a resource is an app,
instance, job, runner or bucket) and up to one of hour, day and month. Grouping
by type shows quantities and rates, one row per rate that applied.

--resource narrows the read to one app, instance, job, runner or bucket by its
name or id, found among the resources that cost something in the period, so a
deleted one still answers. A name two resources share is refused with each
one's id. With the default grouping it is that resource by
type.

The organization's cost needs a billing role. A project's cost needs only read
on the project, and is priced at the organization's real rates.

  fpcloud billing cost
  fpcloud billing cost --group-by project,day
  fpcloud billing cost --project api --group-by resource
  fpcloud billing cost --project api --resource web
  fpcloud billing cost --from 2026-07-01T00:00:00Z --to 2026-08-01T00:00:00Z`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		var q client.CostQuery
		for _, f := range []struct {
			flag string
			into *string
		}{{"from", &q.From}, {"to", &q.To}} {
			raw, _ := cmd.Flags().GetString(f.flag)
			if raw == "" {
				continue
			}
			ts, err := parseTimeRef(raw)
			if err != nil {
				return err
			}
			*f.into = ts.UTC().Format(time.RFC3339)
		}
		// Both or neither: a half-specified period would silently answer a
		// different question than the one asked.
		if (q.From == "") != (q.To == "") {
			return fmt.Errorf("give both --from and --to, or neither")
		}
		groupBy, err := costGroupBy(cmd)
		if err != nil {
			return err
		}
		q.GroupBy = strings.Join(groupBy, ",")

		c := getClient()
		// The org by default, which is what this command has always shown. A
		// project only when one is named on the command line: the current
		// project from config is the default for commands about a project, and
		// would otherwise turn the org's cost into one project's unasked.
		var read func(client.CostQuery) (*client.CostReport, error)
		if cmd.Flag("project").Changed {
			project, perr := requireProject()
			if perr != nil {
				return perr
			}
			read = func(v client.CostQuery) (*client.CostReport, error) {
				return c.ProjectCost(cmd.Context(), project, v)
			}
		} else {
			orgID, oerr := resolveOrgID(cmd)
			if oerr != nil {
				return oerr
			}
			read = func(v client.CostQuery) (*client.CostReport, error) { return c.OrgCost(cmd.Context(), orgID, v) }
		}
		var report *client.CostReport
		withSpinner("Calculating cost...", func() {
			// A resource is named the way the record names it: read the period
			// by resource first, so one deleted since still resolves.
			if name, _ := cmd.Flags().GetString("resource"); name != "" {
				byResource := q
				byResource.GroupBy = "resource"
				var all *client.CostReport
				if all, err = read(byResource); err != nil {
					return
				}
				var id string
				if id, err = costResourceID(all, name); err != nil {
					return
				}
				q.Resource = id
			}
			report, err = read(q)
		})
		if err != nil {
			return err
		}

		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(report)
		}
		headers, rows := costRows(report)
		renderTable(headers, rows)

		fmt.Printf("\n  Total: %s %s\n", report.Total, report.Currency)
		// A credit is taken off the month's invoice, never off the usage
		// (ADR-276), so the total stays what the usage cost, and what the
		// credit took off and what is due are said beneath it.
		if len(report.Credits) > 0 || report.WrittenOff != "" {
			for _, line := range creditLines(report, time.Now()) {
				fmt.Println("  " + line)
			}
			if report.WrittenOff != "" {
				fmt.Printf("  Written off: %s %s, used past the credit and not owed\n", report.WrittenOff, report.Currency)
			}
			fmt.Printf("  Amount due: %s %s\n", report.AmountDue, report.Currency)
		}
		if len(report.Unpriced) > 0 {
			// The total excludes these, so saying nothing would present an
			// understatement as complete.
			parts := make([]string, len(report.Unpriced))
			for i, u := range report.Unpriced {
				parts[i] = u.ResourceType + " " + formatQuantity(u.Quantity) + " " + u.Unit
			}
			fmt.Printf("  Not in the total, no rate yet: %s\n", strings.Join(parts, ", "))
		}
		// Which book produced these rates, next to the total they produced. An
		// org on a card other than the published one otherwise has no way to see
		// why its figures differ from the price page.
		if books := costBooks(report.PriceBooks); books != "" {
			fmt.Println(mutedStyle.Render("  " + books))
		}
		fmt.Println(mutedStyle.Render("  " + costRecency(report.MeteredThrough)))
		return nil
	},
}

// costRecency says how far the total reaches: usage up to the end of the
// newest metered hour, which lands about 50 minutes after it ends, so a
// resource created since has no hour in it yet.
func costRecency(through *time.Time) string {
	if through == nil {
		return "Computed from usage so far, not an invoice. No hour is metered yet."
	}
	return "Computed from usage metered through " + through.UTC().Format("Jan 2 15:04 MST") + ", not an invoice."
}

// creditLines says how each month's credit stands: what of it the
// month's usage consumed, and for the month in progress what is left, how
// many days of the month remain, and when it runs out at the month's pace
// where the server could say. Over the allowance it is fully used, and the
// amount due beneath says what is invoiced above it. An unused part lapses
// with its month, so a past month says only what was applied.
//
// A pool is one total that months draw down, so its line says what the month
// took from it and, for the month in progress, what is left of the pool:
// nothing lapses with the month, and it may run out after it.
func creditLines(report *client.CostReport, now time.Time) []string {
	now = now.UTC()
	lines := make([]string, 0, len(report.Credits))
	for _, cr := range report.Credits {
		pool := cr.Kind == "pool"
		line := fmt.Sprintf("Credit %s: %s of %s %s applied",
			cr.PeriodStart.UTC().Format("2006-01"), formatAmount(cr.Applied), formatAmount(cr.Allowance), report.Currency)
		if pool {
			line = fmt.Sprintf("Credit %s: %s %s applied from the pool",
				cr.PeriodStart.UTC().Format("2006-01"), formatAmount(cr.Applied), report.Currency)
		}
		end := cr.PeriodStart.UTC().AddDate(0, 1, 0)
		if now.Before(cr.PeriodStart.UTC()) || !now.Before(end) {
			lines = append(lines, line)
			continue
		}
		left := amountLeft(cr.Allowance, cr.Applied)
		if pool {
			if left.Sign() <= 0 {
				line += ", the pool is used up"
			} else {
				line += fmt.Sprintf(", %s left", left.FloatString(2))
				if cr.RunsOutAt != nil {
					line += fmt.Sprintf("; at this month's pace it runs out around %s", cr.RunsOutAt.UTC().Format("2 Jan 2006"))
				}
			}
			lines = append(lines, line)
			continue
		}
		days := daysLeft(now, end)
		switch {
		case left.Sign() <= 0:
			line += ", fully used"
		default:
			line += fmt.Sprintf(", %s left, %s", left.FloatString(2), days)
			if cr.RunsOutAt != nil {
				line += fmt.Sprintf("; at this month's pace it runs out around %s", cr.RunsOutAt.UTC().Format("2 Jan"))
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// amountLeft is the allowance less what was applied, exact.
func amountLeft(allowance, applied string) *big.Rat {
	a, ok := new(big.Rat).SetString(allowance)
	if !ok {
		return new(big.Rat)
	}
	b, ok := new(big.Rat).SetString(applied)
	if !ok {
		return new(big.Rat)
	}
	return a.Sub(a, b)
}

// daysLeft counts the days of the month still to come, the day in progress
// included, in UTC: the billing month is a UTC month.
func daysLeft(now, end time.Time) string {
	days := int(math.Ceil(end.Sub(now).Hours() / 24))
	if days <= 1 {
		return "last day of the month (UTC)"
	}
	return fmt.Sprintf("%d days left in the month (UTC)", days)
}

// costResourceID finds the one resource a name means among the rows of a read
// grouped by resource. An id is taken as given. A name is unique only among one
// kind's live resources, so two of one project's can share it (an app and a
// bucket, or a deleted resource and the one that took its name), and the
// refusal lists each by its id, the one spelling that tells them apart, with
// what it cost; --project is suggested only where the projects differ.
func costResourceID(report *client.CostReport, name string) (string, error) {
	var found []client.CostRow
	seen := map[string]bool{}
	for _, r := range report.Rows {
		if r.ResourceID == "" || seen[r.ResourceID] || (r.ResourceID != name && r.ResourceName != name) {
			continue
		}
		seen[r.ResourceID] = true
		found = append(found, r)
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no resource named %q cost anything in this period", name)
	case 1:
		return found[0].ResourceID, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%q names more than one resource; pass one's id to --resource", name)
	projects := map[string]bool{}
	for _, r := range found {
		projects[r.ProjectName] = true
		fmt.Fprintf(&b, "\n  %s  %s, %s in %s, %s %s", r.ResourceID, deletedName(r.ResourceName, r.ResourceDeleted), r.Kind, r.ProjectName, formatAmount(r.Amount), report.Currency)
	}
	if len(projects) > 1 {
		b.WriteString("\nor name its project with --project")
	}
	return "", fmt.Errorf("%s", b.String())
}

// costEntities and costGrains are the --group-by words, each mapped to the
// API's. "type" is the CLI's word for resource_type, short enough to type.
var (
	costEntities = map[string]string{"project": "project", "resource": "resource", "type": "resource_type"}
	costGrains   = map[string]string{"hour": "hour", "day": "day", "month": "month"}
)

// costGroupBy reads --group-by into the API's words, refusing an axis named
// twice before the request rather than after it. Unset is "type", which is
// what this command has always shown.
func costGroupBy(cmd *cobra.Command) ([]string, error) {
	raw, _ := cmd.Flags().GetString("group-by")
	if raw == "" {
		raw = "type"
	}
	return costAxes("--group-by", raw)
}

// costAxes reads a grouping: any of project, resource and type, each at most
// once, combined into one key, and at most one of hour, day and month.
func costAxes(flag, raw string) ([]string, error) {
	var entities []string
	var grain string
	for _, w := range strings.Split(raw, ",") {
		w = strings.TrimSpace(w)
		switch {
		case costEntities[w] != "":
			for _, e := range entities {
				if e == costEntities[w] {
					return nil, fmt.Errorf("%s names %s twice", flag, w)
				}
			}
			entities = append(entities, costEntities[w])
		case costGrains[w] != "" && grain == "":
			grain = costGrains[w]
		case costGrains[w] != "":
			return nil, fmt.Errorf("%s takes one of hour, day, month; %q is a second of one", flag, w)
		default:
			return nil, fmt.Errorf("%s: %q is not one of project, resource, type, hour, day, month", flag, w)
		}
	}
	if grain != "" {
		entities = append(entities, grain)
	}
	return entities, nil
}

// costRows lays a report out by its grouping: the keys asked for, then the
// amount, shown to the cent. The report's own amounts are unrounded so that
// they sum to its total; rounding here is display only, and -o json carries
// them as they came.
func costRows(r *client.CostReport) ([]string, [][]string) {
	has := map[string]bool{}
	for _, g := range r.GroupBy {
		has[g] = true
	}
	var headers []string
	switch {
	case has["hour"]:
		headers = append(headers, "HOUR")
	case has["day"]:
		headers = append(headers, "DAY")
	case has["month"]:
		headers = append(headers, "MONTH")
	}
	if has["project"] || has["resource"] {
		headers = append(headers, "PROJECT")
	}
	if has["resource"] {
		headers = append(headers, "RESOURCE", "KIND")
	}
	if has["resource_type"] {
		headers = append(headers, "TYPE", "QUANTITY", "UNIT", "UNIT PRICE")
	}
	headers = append(headers, "AMOUNT")

	twin := deletedTwins(r.Rows)
	rows := make([][]string, 0, len(r.Rows))
	for _, row := range r.Rows {
		var cells []string
		if row.PeriodStart != nil {
			at := row.PeriodStart.UTC()
			switch {
			case has["hour"]:
				cells = append(cells, at.Format("2006-01-02 15:04 MST"))
			case has["day"]:
				cells = append(cells, at.Format("2006-01-02"))
			default:
				cells = append(cells, at.Format("2006-01"))
			}
		}
		if has["project"] || has["resource"] {
			cells = append(cells, deletedName(twin.project(row), row.ProjectDeleted))
		}
		if has["resource"] {
			name := deletedName(twin.resource(row), row.ResourceDeleted)
			if row.ResourceID == "" {
				// Usage measured on the project and no resource of it. Named,
				// so the rows still visibly add up to the project.
				name = "(project)"
			}
			kind := row.Kind
			if kind == "" {
				kind = "unattributed"
			}
			cells = append(cells, name, kind)
		}
		if has["resource_type"] {
			cells = append(cells, row.ResourceType, formatQuantity(row.Quantity), row.Unit, row.UnitPrice)
		}
		rows = append(rows, append(cells, formatAmount(row.Amount)))
	}
	return headers, rows
}

// twins names the deleted projects, and the deleted resources within one
// project, that share a name with another deleted one. "(deleted)" tells a
// gone one from a live one of the same name, and nothing told two gone ones
// apart; such a row carries the start of its id, as the console's does.
type twins struct{ projects, resources map[string]bool }

func deletedTwins(rows []client.CostRow) twins {
	projectIDs := map[string]map[string]bool{}
	resourceIDs := map[string]map[string]bool{}
	add := func(m map[string]map[string]bool, key, id string) {
		if m[key] == nil {
			m[key] = map[string]bool{}
		}
		m[key][id] = true
	}
	for _, row := range rows {
		if row.ProjectDeleted && row.ProjectID != "" {
			add(projectIDs, row.ProjectName, row.ProjectID)
		}
		if row.ResourceDeleted && row.ResourceID != "" {
			add(resourceIDs, row.ProjectID+"/"+row.ResourceName, row.ResourceID)
		}
	}
	t := twins{projects: map[string]bool{}, resources: map[string]bool{}}
	for name, ids := range projectIDs {
		t.projects[name] = len(ids) > 1
	}
	for key, ids := range resourceIDs {
		t.resources[key] = len(ids) > 1
	}
	return t
}

func (t twins) project(row client.CostRow) string {
	if row.ProjectDeleted && t.projects[row.ProjectName] {
		return row.ProjectName + " " + shortID(row.ProjectID)
	}
	return row.ProjectName
}

func (t twins) resource(row client.CostRow) string {
	if row.ResourceDeleted && t.resources[row.ProjectID+"/"+row.ResourceName] {
		return row.ResourceName + " " + shortID(row.ResourceID)
	}
	return row.ResourceName
}

// shortID is the start of an id, enough to tell two rows apart and to find
// the whole id in -o json.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// deletedName tags a name the record still holds for a project or resource
// that is gone, since a live one may carry the same name.
func deletedName(name string, deleted bool) string {
	if deleted {
		return name + " (deleted)"
	}
	return name
}

// formatAmount shows an unrounded decimal amount to the cent.
func formatAmount(amount string) string {
	v, ok := new(big.Rat).SetString(amount)
	if !ok {
		return amount
	}
	return v.FloatString(2)
}

// costBooks says which rate cards priced the window, and over which part of
// it when there was more than one.
func costBooks(books []client.CostPriceBook) string {
	switch len(books) {
	case 0:
		return ""
	case 1:
		return "Price book: " + books[0].PriceBook
	}
	parts := make([]string, len(books))
	for i, b := range books {
		parts[i] = fmt.Sprintf("%s from %s", b.PriceBook, b.From.UTC().Format("2006-01-02 15:04 MST"))
	}
	return "Price books: " + strings.Join(parts, ", then ")
}

var billingPricesCmd = &cobra.Command{
	Use:   "prices",
	Short: "Show what each resource costs",
	Long: `What a unit of each metered resource costs.

Rates are per unit of whatever the resource is metered in — a core-hour of CPU,
a GiB-hour of memory or storage. Multiply by what ` + "`fpcloud usage`" + ` reports to
get what ` + "`fpcloud billing cost`" + ` will say.

By default this shows YOUR rates: an org can be billed against a rate card other
than the published one, and its invoices use that card rather than the price
page. ` + "`--published`" + ` shows the public list instead, which needs no account and no
billing role — a price is a published fact, and you have to be able to cost a
instance before running one.

The book is printed with the rates. The two are one fact: the same usage totals
differently under a different card, so a rate quoted without its book cannot be
checked against anything.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		published, _ := cmd.Flags().GetBool("published")
		c := getClient()

		show := func(book string, prices []*client.Price, payload any) {
			rows := make([][]string, len(prices))
			for i, p := range prices {
				rows[i] = []string{p.ResourceType, p.Unit, p.UnitPrice + " " + p.Currency}
			}
			render([]string{"RESOURCE", "UNIT", "UNIT PRICE"}, rows, payload)
			if !isStructured(rootCmd.Flag("output").Value.String()) {
				fmt.Println(mutedStyle.Render("  Price book: " + book))
			}
		}

		if !published {
			// A caller with no org — not logged in, or logged in with none yet —
			// still gets an answer, because the published list is a fair one for
			// someone who has no book of their own. The label says which it is.
			if orgID, err := resolveOrgID(cmd); err == nil {
				var own *client.OrgPriceList
				withSpinner("Fetching prices...", func() {
					own, err = c.OrgPrices(cmd.Context(), orgID)
				})
				if err != nil {
					return err
				}
				show(own.PriceBook, own.Prices, own)
				return nil
			}
		}

		var prices []*client.Price
		var err error
		withSpinner("Fetching prices...", func() {
			prices, err = c.ListPrices(cmd.Context())
		})
		if err != nil {
			return err
		}
		show("list (published)", prices, prices)
		return nil
	},
}

var billingInvoicesCmd = &cobra.Command{
	Use:   "invoices [invoice-id]",
	Short: "List invoices for closed periods, or show one of them",
	Long: `An invoice per closed period, or one invoice in full.

Named without an argument this lists the periods, which carry a total and
nothing else. Name an invoice and it is shown with the line items the total is
made of — that is the only place they are readable, and the only way to tell a
period rated to zero from one with no lines rated yet.

A month is invoiced once its usage is all metered, from 06:00 UTC on the first
of the next month, and the invoice never changes after that. Usage that arrives
after its month was invoiced is billed on the next invoice, on a line whose
MONTH is the month it was used in.

A line is one project's usage of one meter, which is the bill's grain. To see
which app or instance the money went to, --by reads the same usage the invoice
billed by project, resource and type, any of them combined into one table,
the way billing cost does for a window; late usage from an earlier month is
in it, under its own month with --by month.

--pdf writes the month's document to a file: the totals, then each project
with its total and a line per meter it used, the document to forward to your
bookkeeping. A month issued as an
invoice is written exactly as it was issued, with its number, the seller and
buyer and the VAT. Any other month is a statement, not a tax invoice.

  fpcloud billing invoices
  fpcloud billing invoices 2a11900f-4773-47ce-8b6e-7182e628fdbf
  fpcloud billing invoices 2a11900f-4773-47ce-8b6e-7182e628fdbf --by resource
An issued invoice is corrected by a credit note, never edited: one invoice
lists its credit notes and what it asks for now, and --credit-note with --pdf
writes one of them, by its number or id, exactly as it was issued.

  fpcloud billing invoices 2a11900f-4773-47ce-8b6e-7182e628fdbf --pdf october.pdf
  fpcloud billing invoices 2a11900f-4773-47ce-8b6e-7182e628fdbf --credit-note FCN-00003 --pdf credit.pdf`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		by, _ := cmd.Flags().GetString("by")
		pdfPath, _ := cmd.Flags().GetString("pdf")
		creditNote, _ := cmd.Flags().GetString("credit-note")
		if len(args) == 1 {
			switch {
			case by != "" && pdfPath != "":
				return fmt.Errorf("--by and --pdf are two readings of one invoice; ask for one")
			case creditNote != "" && pdfPath == "":
				return fmt.Errorf("--credit-note names the credit note --pdf writes; give both")
			case creditNote != "":
				return saveCreditNote(cmd, c, orgID, args[0], creditNote, pdfPath)
			case pdfPath != "":
				return saveInvoiceStatement(cmd, c, orgID, args[0], pdfPath)
			case by != "":
				return showInvoiceUsage(cmd, c, orgID, args[0], by)
			}
			return showInvoice(cmd, c, orgID, args[0])
		}
		if by != "" || pdfPath != "" || creditNote != "" {
			return fmt.Errorf("--by, --pdf and --credit-note read one invoice; name it")
		}

		var invoices []*client.Invoice
		withSpinner("Fetching invoices...", func() {
			invoices, err = c.ListInvoices(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		headers, rows := invoiceRows(invoices)
		render(headers, rows, invoices)
		return nil
	},
}

// invoiceRows lists the invoices, and when any carries a credit or a
// write-off says per month what the usage cost, what each took off and what
// is due, since under a credit the total alone reads as a run of zeros. With
// no credited invoice the list stays a total. When any month was issued as an
// invoice the list names each one's and how its payment stands, and the
// amount is what is to be paid, VAT included.
func invoiceRows(invoices []*client.Invoice) ([]string, [][]string) {
	credited, writtenOff, issued := false, false, false
	for _, inv := range invoices {
		credited = credited || inv.Credit != "" || inv.WrittenOff != ""
		writtenOff = writtenOff || inv.WrittenOff != ""
		issued = issued || inv.Issued != ""
	}
	head := []string{"PERIOD", "STATUS"}
	if issued {
		head = append(head, "INVOICE")
	}
	if writtenOff {
		head = append(head, "USAGE", "CREDIT", "WRITTEN OFF", "DUE")
	} else if credited {
		head = append(head, "USAGE", "CREDIT", "DUE")
	} else if issued {
		head = append(head, "DUE")
	} else {
		head = append(head, "TOTAL")
	}
	if issued {
		head = append(head, "PAYMENT")
	}
	head = append(head, "ID")
	rows := make([][]string, len(invoices))
	for i, inv := range invoices {
		row := []string{inv.PeriodStart.UTC().Format("2006-01"), inv.Status}
		if issued {
			row = append(row, invoiceName(inv))
		}
		if credited {
			orZero := func(v string) string {
				if v == "" {
					return "0.00"
				}
				return v
			}
			credit, off := orZero(inv.Credit), orZero(inv.WrittenOff)
			usage := new(big.Rat)
			if t, ok := new(big.Rat).SetString(inv.Total); ok {
				c, ok1 := new(big.Rat).SetString(credit)
				w, ok2 := new(big.Rat).SetString(off)
				if ok1 && ok2 {
					usage = t.Add(t, c.Add(c, w))
				}
			}
			row = append(row, usage.FloatString(2)+" "+inv.Currency, "-"+formatAmount(credit)+" "+inv.Currency)
			if writtenOff {
				row = append(row, "-"+formatAmount(off)+" "+inv.Currency)
			}
		}
		row = append(row, invoiceDue(inv)+" "+inv.Currency)
		if issued {
			row = append(row, inv.PaymentStatus)
		}
		rows[i] = append(row, inv.ID)
	}
	return head, rows
}

// invoiceName is what a month was issued as: its invoice number, "test" for
// the document of an account that pays in test mode, nothing for a
// statement.
func invoiceName(inv *client.Invoice) string {
	if inv.Issued == "test" {
		return "test"
	}
	return inv.Number
}

// invoiceDue is what the month asks for: an issued invoice's total with its
// VAT, less what its credit notes took off, and a statement's total. An
// invoice credited in full asks for nothing, which is what its row says.
func invoiceDue(inv *client.Invoice) string {
	if inv.Owed != "" {
		return inv.Owed
	}
	if inv.Due != "" {
		return inv.Due
	}
	return inv.Total
}

var billingCreditCmd = &cobra.Command{
	Use:   "credit",
	Short: "Show the credit your organization holds this month",
	Long: `The credit your organization holds for the month in progress: what its
invoices are taken down by, why, and the months it covers.

Usage is metered and priced at your rates as for everyone; the credit is one
line at the bottom of the invoice, capped at what the month cost, so usage
above it is what you are invoiced. The platform operator grants it; nothing
here sets it.

A credit is one of two kinds. A monthly credit is an amount each month: an
unused part lapses with its month and nothing carries over. A pool is one
total, used once: each month takes what it cost from what is left, and what a
month does not use stays for the next, until the pool is used up or its last
month ends.

` + "`fpcloud billing cost`" + ` shows how much of this month's credit the usage so far
has used, what is left, and when it runs out at this month's pace.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var credit *client.OrgCredit
		withSpinner("Fetching credit...", func() {
			credit, err = c.GetOrgCredit(cmd.Context(), orgID)
		})
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			// Not an error: most organizations hold none, and the read says so.
			if isStructured(rootCmd.Flag("output").Value.String()) {
				render(nil, nil, nil)
				return nil
			}
			fmt.Println("No credit this month.")
			return nil
		}
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, credit)
			return nil
		}
		pool := credit.Kind == "pool"
		if pool {
			fmt.Printf("Credit: %s %s in total\n", formatAmount(credit.Amount), credit.Currency)
			left := fmt.Sprintf("Left:   %s %s", formatAmount(credit.Remaining), credit.Currency)
			if credit.Low {
				left += " (less than a fifth)"
			}
			fmt.Println(left)
		} else {
			fmt.Printf("Credit: %s %s a month\n", formatAmount(credit.Amount), credit.Currency)
		}
		fmt.Printf("Since:  %s\n", credit.EffectiveFrom.UTC().Format("January 2006"))
		if credit.EffectiveTo != nil {
			// The month a credit ends is the first it no longer covers; the
			// last covered month is the one a person reads it as.
			fmt.Printf("Until:  %s (last month covered)\n", credit.EffectiveTo.UTC().AddDate(0, -1, 0).Format("January 2006"))
		} else if pool {
			fmt.Println("Until:  used up")
		} else {
			fmt.Println("Until:  withdrawn")
		}
		if pool && credit.StopsAtZero {
			fmt.Println(mutedStyle.Render("One total, used once. When it is used up, this organization's apps, jobs, runners and websites stop; its data is kept. To keep it running past that, run `fpcloud billing credit request`."))
		} else if pool {
			fmt.Println(mutedStyle.Render("One total, used once: what a month does not use stays for the next."))
		} else {
			fmt.Println(mutedStyle.Render("An unused part lapses with its month; nothing carries over."))
		}
		return nil
	},
}

var billingCreditRequestCmd = &cobra.Command{
	Use:   "request",
	Short: "Ask the operators to keep the organization running past its credit",
	Long: `Ask the operators to let the organization keep running past its credit,
or start again once it has stopped. An organization on a pool credit that
stops when the pool is used up asks here; so can any other.

Only a billing admin of the organization may ask; an owner is one. An
organization holds one open request: asking again while one is open shows that
one and sends nothing new. A request closes when the operators grant or add
credit, or let the organization run past it, or after seven days. They answer
by mail to the address that asked.

  fpcloud billing credit request --note "we launch on Monday"`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		note, _ := cmd.Flags().GetString("note")
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var req *client.CreditRequest
		withSpinner("Sending request...", func() {
			req, err = c.RequestCredit(cmd.Context(), orgID, client.RequestCreditRequest{Note: note})
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			return renderData(req)
		}
		rows := [][]string{
			{"Asked by", req.RequestedBy},
			{"Asked at", req.CreatedAt.UTC().Format("2006-01-02 15:04 MST")},
		}
		if req.Note != "" {
			rows = append(rows, []string{"Note", req.Note})
		}
		fmt.Println(renderInfoBox("Credit Request", rows))
		fmt.Println(mutedStyle.Render("The operators answer by mail to the address above."))
		return nil
	},
}

var billingCreditRequestsCmd = &cobra.Command{
	Use:   "requests",
	Short: "Show the organization's open request to keep running past its credit",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var reqs []client.CreditRequest
		withSpinner("Fetching requests...", func() {
			reqs, err = c.ListCreditRequests(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		rows := make([][]string, 0, len(reqs))
		for _, r := range reqs {
			rows = append(rows, []string{r.RequestedBy, r.CreatedAt.UTC().Format("2006-01-02 15:04"), r.Note})
		}
		render([]string{"ASKED BY", "ASKED AT", "NOTE"}, rows, reqs)
		return nil
	},
}

func showInvoice(cmd *cobra.Command, c *client.Client, orgID, invoiceID string) error {
	var inv *client.Invoice
	var err error
	withSpinner("Fetching invoice...", func() {
		inv, err = c.GetInvoice(cmd.Context(), orgID, invoiceID)
	})
	if err != nil {
		return err
	}
	if isStructured(rootCmd.Flag("output").Value.String()) {
		return renderData(inv)
	}

	rows := make([][]string, len(inv.Lines))
	for i, l := range inv.Lines {
		month := l.UsagePeriodStart.UTC().Format("2006-01")
		// The credit taken off the invoice (ADR-276): no resource, no
		// quantity, no rate, so those cells say nothing rather than
		// something that is not there.
		if l.Kind != "usage" {
			label := "credit"
			if l.Kind == "write_off" {
				label = "written off: " + l.Description
			}
			rows[i] = []string{month, "", label, "", "", "", l.Amount}
			continue
		}
		project := l.ProjectName
		if project == "" {
			project = "(org)"
		}
		rows[i] = []string{month, project, l.ResourceType, formatQuantity(l.Quantity), l.Unit, l.UnitPrice, l.Amount}
	}
	// The unit price is a column, not a footnote: it is the rate this line
	// was BILLED at, stored on the invoice, and it is what a dispute is
	// settled against. A period spanning a price change shows the same
	// resource twice, once per rate. MONTH is the month the usage belongs
	// to, which differs from the invoice's own for usage that arrived after
	// its month was invoiced (ADR-269).
	renderTable([]string{"MONTH", "PROJECT", "RESOURCE", "QUANTITY", "UNIT", "UNIT PRICE", "AMOUNT"}, rows)

	fmt.Printf("\n  %s — %s\n", inv.PeriodStart.UTC().Format("2006-01-02"), inv.PeriodEnd.UTC().Format("2006-01-02"))
	if inv.Issued == "" {
		fmt.Printf("  Total: %s %s (%s)\n", inv.Total, inv.Currency, inv.Status)
		return nil
	}
	if inv.Number != "" {
		fmt.Printf("  Invoice %s\n", inv.Number)
	} else {
		fmt.Println("  Test document, not an invoice: the organization pays in test mode and nothing here is owed")
	}
	fmt.Printf("  Total excluding VAT: %s %s (%s)\n", inv.Total, inv.Currency, inv.Status)
	vat := "VAT " + inv.VATRate + "%"
	if inv.VATTreatment == "reverse_charge" {
		vat += ", reverse charge"
	}
	fmt.Printf("  %s: %s %s\n", vat, inv.VAT, inv.Currency)
	if inv.VATSEK != "" {
		fmt.Printf("  VAT in SEK: %s (ECB rate %s of %s)\n", inv.VATSEK, inv.SEKRate, inv.SEKRateDate)
	}
	fmt.Printf("  To pay: %s %s\n", inv.Due, inv.Currency)
	if len(inv.CreditNotes) > 0 {
		fmt.Println()
		notes := make([][]string, len(inv.CreditNotes))
		for i, cn := range inv.CreditNotes {
			number := cn.Number
			if number == "" {
				number = "(test)"
			}
			notes[i] = []string{number, cn.IssuedAt.UTC().Format("2006-01-02"), "-" + cn.Total + " " + cn.Currency, cn.Reason, cn.ID}
		}
		renderTable([]string{"CREDIT NOTE", "DATE", "CREDITED", "REASON", "ID"}, notes)
		fmt.Printf("\n  Now asks for: %s %s\n", inv.Owed, inv.Currency)
	}
	if len(inv.Movements) > 0 {
		fmt.Println()
		moves := make([][]string, len(inv.Movements))
		for i, m := range inv.Movements {
			amount := ""
			if m.Amount != "" {
				amount = signed(m.Amount) + " " + inv.Currency
			}
			moves[i] = []string{m.At.UTC().Format("2006-01-02"), movementWords(m), amount}
		}
		renderTable([]string{"DATE", "WHAT HAPPENED", "LEFT TO PAY"}, moves)
		fmt.Println()
	}
	// A paid invoice a refund alone left short asks for nothing, so only an
	// unpaid one says what is left; one that received more than it asks for
	// says what goes back.
	if inv.PaymentStatus == "unpaid" && inv.Outstanding != "" {
		fmt.Printf("  Left to pay: %s %s\n", inv.Outstanding, inv.Currency)
	}
	if back, over := strings.CutPrefix(inv.Outstanding, "-"); over {
		fmt.Printf("  To be paid back: %s %s\n", back, inv.Currency)
	}
	if words := invoicePaymentWords(inv); words != "" {
		fmt.Println("  " + words)
	}
	return nil
}

// movementWords names a movement of an invoice's money as its row reads.
func movementWords(m *client.InvoiceMovement) string {
	switch m.Kind {
	case client.MovementNotPaid:
		return "Not paid"
	case client.MovementCreditNote:
		if m.Number != "" {
			return "Credit note " + m.Number
		}
		return "Credit note"
	case client.MovementPayment:
		return "Paid by card"
	case client.MovementRefund:
		return "Paid back to the card"
	case client.MovementChargeback:
		return "Card dispute"
	case client.MovementChargebackReversed:
		return "Card dispute reversed"
	}
	return m.Kind
}

// signed writes a decimal amount with its sign, a plus on one that has none.
func signed(amount string) string {
	if strings.HasPrefix(amount, "-") || strings.HasPrefix(amount, "+") {
		return amount
	}
	return "+" + amount
}

// invoicePaymentWords says how an issued invoice stands with its payment,
// and for an unpaid one where it is paid and when the organization stops.
// The CLI reads payment state and starts no payment: a payment is completed
// in a browser, so it starts in the console.
func invoicePaymentWords(inv *client.Invoice) string {
	switch inv.PaymentStatus {
	case "paid":
		if inv.PaidAt != nil {
			return "Paid " + inv.PaidAt.UTC().Format("2006-01-02")
		}
		return "Paid"
	case "processing":
		if inv.InFlight != nil {
			switch inv.InFlight.Purpose {
			case "charge":
				return "The card on file is being charged"
			case "pay_now":
				return "A payment was started in the console and has not finished"
			}
		}
		return "Payment in progress"
	case "credited":
		return "Credited in full: nothing is to be paid"
	case "scheduled":
		if inv.DueBy == "card" {
			return "The card on file is charged on " + inv.ChargeOn
		}
		return "No card on file: pay it on its page in the console by " + inv.ChargeOn
	case "unpaid":
		words := "Unpaid: a billing admin pays it on its page in the console"
		if inv.SuspendsOn != nil {
			words += "; the organization is suspended on " + inv.SuspendsOn.UTC().Format("2006-01-02") + " if it is still unpaid"
		}
		return words
	}
	return ""
}

// showInvoiceUsage prints the usage one invoice billed at the grouping asked
// for, in the cost table's layout, with the invoice's own total beneath: the
// rows are exact and sum to the usage, the invoice rounds per line, and the
// credit, if any, is the invoice's line and not in these rows.
func showInvoiceUsage(cmd *cobra.Command, c *client.Client, orgID, invoiceID, by string) error {
	axes, err := costAxes("--by", by)
	if err != nil {
		return err
	}
	var report *client.CostReport
	withSpinner("Fetching invoice...", func() {
		report, err = c.InvoiceUsage(cmd.Context(), orgID, invoiceID, client.InvoiceUsageQuery{GroupBy: strings.Join(axes, ",")})
	})
	if err != nil {
		return err
	}
	if isStructured(rootCmd.Flag("output").Value.String()) {
		return renderData(report)
	}
	headers, rows := costRows(report)
	renderTable(headers, rows)
	fmt.Printf("\n  Usage: %s %s, as billed on this invoice\n", report.Total, report.Currency)
	return nil
}

// saveInvoiceStatement writes the invoice's PDF statement to path, which is
// created or replaced, and says where it went.
func saveInvoiceStatement(cmd *cobra.Command, c *client.Client, orgID, invoiceID, path string) error {
	var body io.ReadCloser
	var err error
	withSpinner("Fetching the document...", func() {
		body, err = c.InvoiceStatement(cmd.Context(), orgID, invoiceID)
	})
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	fmt.Printf("Wrote %s (%d bytes).\n", path, n)
	return nil
}

// saveCreditNote writes one credit note of an invoice, named by its number or
// id, to path as the PDF it was issued as.
func saveCreditNote(cmd *cobra.Command, c *client.Client, orgID, invoiceID, ref, path string) error {
	var inv *client.Invoice
	var err error
	withSpinner("Fetching invoice...", func() {
		inv, err = c.GetInvoice(cmd.Context(), orgID, invoiceID)
	})
	if err != nil {
		return err
	}
	var id string
	for _, cn := range inv.CreditNotes {
		if cn.ID == ref || (cn.Number != "" && cn.Number == ref) {
			id = cn.ID
		}
	}
	if id == "" {
		return fmt.Errorf("invoice %s has no credit note %q; fpcloud billing invoices %s lists them", invoiceID, ref, invoiceID)
	}
	var body io.ReadCloser
	withSpinner("Fetching the document...", func() {
		body, err = c.CreditNoteDocument(cmd.Context(), orgID, invoiceID, id)
	})
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	fmt.Printf("Wrote %s (%d bytes).\n", path, n)
	return nil
}

var billingBudgetCmd = &cobra.Command{
	Use:   "budget",
	Short: "Set a spend target and get told when you approach it",
	Long: `A budget is an alerting threshold, never a cap.

Nothing is refused when you cross it — fpcloud records the crossing and says so.
A cap would have to answer "what happens when it is hit", and every answer
(refusing deploys, stopping workloads) is worse than the overspend it prevents.

Reading a budget needs a billing role; setting one needs billing.admin.`,
}

var billingBudgetShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the budget and the thresholds already crossed",
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var view *client.BudgetView
		withSpinner("Fetching budget...", func() {
			view, err = c.GetBudget(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, view)
			return nil
		}
		if view.Budget == nil {
			fmt.Println("No budget set. `fpcloud billing budget set --amount 100` to add one.")
			return nil
		}
		fmt.Printf("Budget: %s %s  (alerts at %s)\n",
			view.Budget.Amount, view.Budget.Currency, percentList(view.Budget.Thresholds))
		if len(view.Alerts) == 0 {
			fmt.Println("No thresholds crossed.")
			return nil
		}
		rows := make([][]string, len(view.Alerts))
		for i, a := range view.Alerts {
			rows[i] = []string{
				a.PeriodStart.Format("2006-01"),
				fmt.Sprintf("%d%%", a.ThresholdPercent),
				a.Amount + " " + a.Currency,
				a.CreatedAt.Format(time.RFC3339),
			}
		}
		render([]string{"PERIOD", "THRESHOLD", "SPEND AT CROSSING", "WHEN"}, rows, view.Alerts)
		return nil
	},
}

var billingBudgetSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Set the budget for the period",
	RunE: func(cmd *cobra.Command, args []string) error {
		amount, _ := cmd.Flags().GetString("amount")
		if amount == "" {
			return fmt.Errorf("--amount is required")
		}
		thresholds, _ := cmd.Flags().GetIntSlice("alert-at")
		currency, _ := cmd.Flags().GetString("currency")
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var b *client.BillingBudget
		withSpinner("Setting budget...", func() {
			b, err = c.SetBudget(cmd.Context(), orgID, client.SetBudgetRequest{
				Amount: amount, Currency: currency, Thresholds: thresholds,
			})
		})
		if err != nil {
			return err
		}
		fmt.Printf("Budget set to %s %s; alerts at %s\n", b.Amount, b.Currency, percentList(b.Thresholds))
		return nil
	},
}

var billingBudgetUnsetCmd = &cobra.Command{
	Use:   "unset",
	Short: "Remove the budget, stopping further alerts",
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		withSpinner("Removing budget...", func() {
			err = c.DeleteBudget(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		fmt.Println("Budget removed. Crossings already recorded are kept.")
		return nil
	},
}

// billingPaymentMethodCmd is hidden while paying by card is switched on only
// for the organizations the operators chose: everyone else would read a
// command that answers "this organization does not pay by card".
var billingPaymentMethodCmd = &cobra.Command{
	Use:    "payment-method",
	Short:  "Show or remove the card invoices are charged to",
	Hidden: true,
	Long: `The card each month's invoice is charged to.

A card is added from the Billing page in the console, where it is entered on
the payment provider's own page and kept by the provider: Fogpipe never sees
the card number, only its brand, last four digits and expiry. Nothing here
starts a payment. A card is replaced at any time, by adding another in the
console. It is removed only once nothing in the organization costs money and
nothing is owed or still to be invoiced: show says what stands in the way.
Reading needs a billing role; removing a card needs billing.admin.`,
}

var billingPaymentMethodShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the card on file",
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var pm *client.PaymentMethod
		withSpinner("Fetching payment method...", func() {
			pm, err = c.GetPaymentMethod(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, pm)
			return nil
		}
		printPaymentMethod(pm)
		return nil
	},
}

var billingPaymentMethodDeleteCmd = &cobra.Command{
	Use:   "delete",
	Short: "Remove the card on file",
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		// What stands in the way is said before anything is asked.
		pm, err := c.GetPaymentMethod(cmd.Context(), orgID)
		if err != nil {
			return err
		}
		if r := pm.Removal; r != nil && !r.Allowed {
			return fmt.Errorf("the card on file cannot be removed yet:\n  %s\nIt can be replaced in the console",
				strings.Join(cardRemovalBlockers(r), "\n  "))
		}
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			ok, err := confirm("Remove the card on file?", "Nothing that costs money can be created until a card is added again.", "Remove")
			if err != nil || !ok {
				return err
			}
		}
		withSpinner("Removing card...", func() {
			err = c.DeletePaymentMethod(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		fmt.Println("Card removed.")
		return nil
	},
}

// billingPaymentsCmd is hidden for the reason billingPaymentMethodCmd is.
var billingPaymentsCmd = &cobra.Command{
	Use:    "payments <payment-id>",
	Short:  "Show one payment made through the payment provider",
	Hidden: true,
	Args:   cobra.ExactArgs(1),
	Long: `One payment of the organization: adding a card, an invoice paid on the
payment provider's page, or the card on file charged on an invoice's day. It
says whether it went through, and why not when the provider said. While it is
in flight it is read again from the provider. Needs a billing role.

  fpcloud billing payments 6f1c...`,
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		follow, _ := cmd.Flags().GetBool("follow")
		var p *client.BillingPayment
		deadline := time.Now().Add(time.Minute)
		for {
			withSpinner("Fetching payment...", func() {
				p, err = c.GetBillingPayment(cmd.Context(), orgID, args[0])
			})
			if err != nil {
				return err
			}
			if !follow || !paymentInFlight(p.Status) || time.Now().After(deadline) {
				break
			}
			time.Sleep(3 * time.Second)
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, p)
			return nil
		}
		fmt.Println(paymentWords(p))
		return nil
	},
}

func paymentInFlight(status string) bool {
	switch status {
	case "creating", "open", "pending", "authorized":
		return true
	}
	return false
}

// paymentWords says what a payment was for and how it ended, in a line.
func paymentWords(p *client.BillingPayment) string {
	what := "Adding a card"
	switch p.Purpose {
	case "pay_now":
		what = "Paying invoice " + p.InvoiceID + ", " + p.Amount + " " + p.Currency + ","
	case "charge":
		what = "Charging the card on file for invoice " + p.InvoiceID + ", " + p.Amount + " " + p.Currency + ","
	}
	var outcome string
	switch {
	case p.Status == "paid" && p.Purpose == "setup":
		outcome = "went through: the card is on file."
	case p.Status == "paid":
		outcome = "went through."
	case paymentInFlight(p.Status):
		outcome = "is still in progress (" + p.Status + ")."
		if p.CheckoutURL != "" {
			outcome += " Complete it at " + p.CheckoutURL
		}
	default:
		outcome = "did not go through (" + p.Status
		if p.FailureReason != "" {
			outcome += ": " + p.FailureReason
		}
		outcome += "). Nothing was charged."
	}
	line := what + " " + outcome
	if p.Mode == "test" {
		line += " Test mode: no money moves."
	}
	for _, c := range p.ThenCharges {
		line += "\n  " + listedChargeWords(c, p.Currency)
	}
	return line
}

// listedChargeWords says how one invoice a payment listed stands: charged to
// the card the payment kept, or why not.
func listedChargeWords(c client.ListedCharge, currency string) string {
	invoice := "The invoice for " + c.PeriodStart.Format("January 2006")
	amount := c.Amount + " " + currency
	switch c.State {
	case "waiting":
		return invoice + " is charged " + amount + " to the card once this payment is paid."
	case "charging":
		return invoice + " is being charged " + amount + " to the card."
	case "paid":
		return invoice + " was charged to the card and is paid."
	case "failed":
		return invoice + " is still unpaid: the card could not be charged " + amount + "."
	case "skipped":
		return invoice + " was paid or credited meanwhile and was not charged."
	case "card_not_kept":
		return invoice + " was not charged and is still unpaid: the card was not kept."
	}
	return invoice + " was not charged."
}

// billingDetailsCmd is hidden for the reason billingPaymentMethodCmd is: the
// details go on invoices only for the organizations that pay by card.
var billingDetailsCmd = &cobra.Command{
	Use:    "details",
	Short:  "Show or set who invoices are made out to",
	Hidden: true,
	Long: `Who the organization's invoices are made out to: the legal name, the
address, and a VAT number when it is a business that has one.

Reading needs a billing role; setting needs billing.admin. An invoice already
issued keeps the details it was issued with.`,
}

var billingDetailsShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show who invoices are made out to",
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var d *client.BillingDetails
		withSpinner("Fetching billing details...", func() {
			d, err = c.GetBillingDetails(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, d)
			return nil
		}
		printBillingDetails(d)
		return nil
	},
}

var billingDetailsSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Set who invoices are made out to",
	Example: `  fpcloud billing details set --name "Example AB" \
    --address "Storgatan 1" --postal-code "211 34" --city Malmö --country SE \
    --vat-number SE556000000001
  fpcloud billing details set --name "Anna Andersson" \
    --address "Storgatan 1" --postal-code "211 34" --city Malmö --country SE
  fpcloud billing details set --name "Anna Andersson" --country SE   # the address can follow, until it is set`,
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		flag := func(name string) string {
			v, _ := cmd.Flags().GetString(name)
			return v
		}
		req := client.SetBillingDetailsRequest{
			LegalName:    flag("name"),
			AddressLine1: flag("address"),
			AddressLine2: flag("address2"),
			PostalCode:   flag("postal-code"),
			City:         flag("city"),
			Country:      flag("country"),
			VATNumber:    flag("vat-number"),
		}
		c := getClient()
		var d *client.BillingDetails
		withSpinner("Saving billing details...", func() {
			d, err = c.SetBillingDetails(cmd.Context(), orgID, req)
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, d)
			return nil
		}
		printBillingDetails(d)
		return nil
	},
}

// billingOnboardingCmd is hidden for the reason billingDetailsCmd is.
var billingOnboardingCmd = &cobra.Command{
	Use:    "onboarding",
	Short:  "Show what is left before the first billable resource",
	Hidden: true,
	Long: `Where the organization stands with its onboarding: the invoice details,
then an owner accepting the terms and asking for the service to start.

Reading needs read access to the organization. The details are set with
"fpcloud billing details set"; the terms are accepted by an owner in the
console, since agreeing is a person's act.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := resolveOrgID(cmd)
		if err != nil {
			return err
		}
		c := getClient()
		var o *client.Onboarding
		withSpinner("Fetching onboarding...", func() {
			o, err = c.GetOnboarding(cmd.Context(), orgID)
		})
		if err != nil {
			return err
		}
		if isStructured(rootCmd.Flag("output").Value.String()) {
			render(nil, nil, o)
			return nil
		}
		fmt.Println(onboardingWords(o))
		return nil
	},
}

// onboardingWords says where an onboarding stands and what is next.
func onboardingWords(o *client.Onboarding) string {
	switch {
	case !o.Required:
		return "This organization is not invoiced: there is nothing to onboard."
	case o.OnboardedAt != nil:
		return "Onboarded on " + o.OnboardedAt.Format("2 January 2006") + ", under the terms of " + o.OnboardedTerms + "."
	case o.Held:
		return "Not onboarded, and it does not have to be yet: this organization runs on its credit alone and is stopped when the credit is used up. Setting up billing in the console (invoice details, a card, then an owner's confirmation) lets it continue past the credit."
	case !o.Details:
		return "Not onboarded, so nothing that costs money can be created. Next: set who is invoiced with `fpcloud billing details set`, then a card is added and an owner confirms in the console."
	case !o.Card:
		return "Not onboarded, so nothing that costs money can be created. The invoice details are set. Next: a billing admin adds a card in the console, then an owner confirms there."
	default:
		return "Not onboarded, so nothing that costs money can be created. The invoice details are set and a card is on file. Next: an owner confirms under the terms of " + o.TermsVersion + " in the console."
	}
}

// printBillingDetails prints the details as an invoice's address block reads.
func printBillingDetails(d *client.BillingDetails) {
	if d.LegalName == "" {
		fmt.Println("No billing details set. `fpcloud billing details set` to set them.")
		return
	}
	fmt.Println(d.LegalName)
	// A name and a country alone, before the address is given.
	if d.AddressLine1 == "" {
		fmt.Println(d.Country)
		fmt.Println("No address yet: invoices need one. `fpcloud billing details set` with the address to complete them.")
		return
	}
	fmt.Println(d.AddressLine1)
	if d.AddressLine2 != "" {
		fmt.Println(d.AddressLine2)
	}
	fmt.Printf("%s %s\n", d.PostalCode, d.City)
	fmt.Println(d.Country)
	if d.VATNumber != "" {
		status := map[string]string{
			"confirmed":     "confirmed by the EU's VAT register",
			"not_confirmed": "not confirmed by the EU's VAT register",
			"unchecked":     "not checked yet",
		}[d.VATNumberStatus]
		if status == "" {
			status = d.VATNumberStatus
		}
		fmt.Printf("VAT number: %s (%s)\n", d.VATNumber, status)
	}
	switch d.VATTreatment {
	case "reverse_charge":
		fmt.Println("Invoices carry no VAT: reverse charge.")
	case "standard":
		if d.VATReverseChargeOnceConfirmed {
			fmt.Println("Invoices carry Swedish VAT until the VAT number is confirmed, then none: reverse charge. An invoice issued before then keeps its VAT.")
		} else {
			fmt.Println("Invoices carry Swedish VAT.")
		}
	}
}

// printPaymentMethod says how the organization pays, in the terms a billing
// admin acts on.
func printPaymentMethod(pm *client.PaymentMethod) {
	if pm.Payments == "off" {
		fmt.Println("This organization does not pay by card.")
		return
	}
	if pm.Payments == "test" {
		fmt.Println("Test mode: no money moves; use the payment provider's test cards.")
	}
	if pm.Card == nil {
		fmt.Println("No card on file. Add one on the Billing page in the console.")
	} else {
		card := pm.Card.Brand
		if pm.Card.Last4 != "" {
			card += " ending " + pm.Card.Last4
		}
		if pm.Card.Expiry != "" {
			card += ", expires " + pm.Card.Expiry
		}
		fmt.Printf("Card on file: %s (added %s)\n", card, pm.Card.Since.Format("2006-01-02"))
		if r := pm.Removal; r != nil && !r.Allowed {
			fmt.Println("It can be replaced in the console. It cannot be removed yet:")
			for _, line := range cardRemovalBlockers(r) {
				fmt.Println("  " + line)
			}
		}
	}
	if u := pm.Unpaid; u != nil && len(u.Invoices) > 0 {
		noun := "invoices are"
		if len(u.Invoices) == 1 {
			noun = "invoice is"
		}
		fmt.Printf("%d %s unpaid, %s %s in all.", len(u.Invoices), noun, u.Total, u.Currency)
		if pm.Card == nil {
			fmt.Print(" Adding a card on the Billing page in the console pays them.")
		}
		fmt.Println()
	}
	if u := pm.Unpaid; u != nil && u.PaymentInFlight != "" {
		fmt.Printf("A payment of an unpaid invoice is not finished: fpcloud billing payments %s\n", u.PaymentInFlight)
	}
	if pm.StopsWithoutCard {
		if pm.Card == nil {
			fmt.Println("With a card the organization keeps running when its credit is used up, and what it uses above the credit is invoiced.")
		} else {
			fmt.Println("Without a card the organization stops when its credit is used up, at once if none is left.")
		}
	}
	if s := pm.Setup; s != nil {
		switch s.Status {
		case "creating", "open", "pending", "authorized":
			fmt.Printf("A card is being added (%s)", s.Status)
			if s.CheckoutURL != "" {
				fmt.Printf(": %s", s.CheckoutURL)
			}
			fmt.Println()
		default:
			line := "The last attempt to add a card ended " + s.Status
			if s.FailureReason != "" {
				line += " (" + s.FailureReason + ")"
			}
			fmt.Println(line + ".")
		}
	}
}

// cardRemovalBlockers says what stands in the way of removing the card on
// file, one line each.
func cardRemovalBlockers(r *client.CardRemoval) []string {
	var out []string
	for _, res := range r.Resources {
		out = append(out, fmt.Sprintf("%s %s in project %s costs money while it exists", res.Kind, res.Name, res.ProjectName))
	}
	if more := r.ResourceCount - len(r.Resources); more > 0 {
		out = append(out, fmt.Sprintf("and %d more resources that cost money", more))
	}
	for _, inv := range r.Invoices {
		out = append(out, fmt.Sprintf("the invoice for %s is not paid (%s %s)", inv.PeriodStart.Format("January 2006"), inv.Outstanding, r.Currency))
	}
	if r.UsageNotInvoiced != "" {
		out = append(out, fmt.Sprintf("usage not yet invoiced comes to %s %s, charged to the card with the month's invoice", r.UsageNotInvoiced, r.Currency))
	}
	return out
}

// percentList renders thresholds as "50%, 90%, 100%".
func percentList(thresholds []int) string {
	parts := make([]string, len(thresholds))
	for i, t := range thresholds {
		parts[i] = fmt.Sprintf("%d%%", t)
	}
	return strings.Join(parts, ", ")
}

func init() {
	billingCostCmd.Flags().String("from", "", "Start of the period: RFC3339 timestamp, or an offset like 30d/12h; given together with --to (default: the month so far)")
	billingCostCmd.Flags().String("to", "", "End of the period: RFC3339 timestamp, or an offset like 1d; given together with --from")
	billingCostCmd.Flags().String("group-by", "", "Any of project, resource, type, combined, and one of hour, day, month (default type)")
	billingCostCmd.Flags().String("resource", "", "One app, instance, job, runner or bucket, by name or id")
	billingInvoicesCmd.Flags().String("by", "", "Read one invoice's usage by any of project, resource, type, combined, and/or month, day, hour")
	billingInvoicesCmd.Flags().String("pdf", "", "Write one invoice as a PDF statement to this file")
	billingInvoicesCmd.Flags().String("credit-note", "", "With --pdf, write this credit note of the invoice instead, by its number or id")

	billingBudgetSetCmd.Flags().String("amount", "", "Target spend for the period, e.g. 250 (required)")
	billingBudgetSetCmd.Flags().String("currency", "", "Currency of the amount (default: the one the organization is billed in; another is refused)")
	billingBudgetSetCmd.Flags().IntSlice("alert-at", nil, "Percentages to alert at (default 50,90,100)")
	billingBudgetCmd.AddCommand(billingBudgetShowCmd, billingBudgetSetCmd, billingBudgetUnsetCmd)
	billingPaymentMethodDeleteCmd.Flags().BoolP("yes", "y", false, "Skip the confirmation prompt")
	billingPaymentMethodCmd.AddCommand(billingPaymentMethodShowCmd, billingPaymentMethodDeleteCmd)
	billingPaymentsCmd.Flags().Bool("follow", false, "Read it again until it is no longer in flight, for at most a minute")
	billingDetailsSetCmd.Flags().String("name", "", "The company's registered name, or a person's name")
	billingDetailsSetCmd.Flags().String("address", "", "Street address")
	billingDetailsSetCmd.Flags().String("address2", "", "Second address line")
	billingDetailsSetCmd.Flags().String("postal-code", "", "Postal code")
	billingDetailsSetCmd.Flags().String("city", "", "City")
	billingDetailsSetCmd.Flags().String("country", "", "Two-letter code of an EU member state, such as SE")
	billingDetailsSetCmd.Flags().String("vat-number", "", "A business's VAT number with its country prefix, such as SE556000000001")
	billingDetailsCmd.AddCommand(billingDetailsShowCmd, billingDetailsSetCmd)
	billingCreditRequestCmd.Flags().String("note", "", "why, for the operator who answers")
	billingCreditCmd.AddCommand(billingCreditRequestCmd, billingCreditRequestsCmd)

	billingPricesCmd.Flags().Bool("published", false, "Show the public price list rather than your org's own rates")
	billingCmd.AddCommand(billingCostCmd, billingPricesCmd, billingInvoicesCmd, billingCreditCmd, billingBudgetCmd, billingPaymentMethodCmd, billingPaymentsCmd, billingDetailsCmd, billingOnboardingCmd)
	rootCmd.AddCommand(billingCmd)
}

// estimateFlag is `--estimate` on every command that sizes something: print
// what the spec would cost at the organization's rates and stop, creating or
// changing nothing. The same body the command would send is what is
// quoted, so a quote never drifts from the command.
func estimateFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("estimate", false, "Print what this would cost a month at your organization's rates, and do nothing")
}

// estimating reports whether the command was asked only to quote.
func estimating(cmd *cobra.Command) bool {
	v, _ := cmd.Flags().GetBool("estimate")
	return v
}

// printQuote prints a quote the way `billing cost` prints cost: one row per
// resource type with its quantity an hour, its rate and its month, then the
// range and what the number leaves out. A quantity is a range when the spec
// is one, so an app that sleeps reads "0 – 1.5" and a fixed size one number.
func printQuote(q *client.Quote) error {
	if isStructured(rootCmd.Flag("output").Value.String()) {
		return renderData(q)
	}
	// A spec with nothing fixed (a bucket) is only what it grows into: its
	// rate is the answer, and a total would read as free.
	if len(q.Lines) == 0 {
		for _, a := range q.Accrues {
			if a.UnitPrice != "" {
				fmt.Printf("  %s: %s, as it fills\n", a.ResourceType, accrualRate(a, q.Currency))
			}
		}
		fmt.Printf("  Price book: %s\n", q.PriceBook)
		for _, u := range q.Unpriced {
			fmt.Println(mutedStyle.Render(fmt.Sprintf("  %s has no rate in this book yet; it is not free.", u)))
		}
		return nil
	}
	span := func(lo, hi string) string {
		if lo == hi {
			return hi
		}
		return lo + " – " + hi
	}
	headers := []string{"RESOURCE", "PER HOUR", "UNIT", "RATE", "PER MONTH"}
	if q.Hours == 0 {
		headers = []string{"RESOURCE", "PER RUN-HOUR", "UNIT", "RATE"}
	}
	rows := make([][]string, 0, len(q.Lines))
	for _, l := range q.Lines {
		rate, month := l.UnitPrice, span(l.AmountMin, l.AmountMax)
		if rate == "" {
			rate, month = mutedStyle.Render("not priced"), mutedStyle.Render("not in the total")
		}
		row := []string{l.ResourceType, span(l.QuantityMin, l.QuantityMax), l.Unit, rate}
		if q.Hours != 0 {
			row = append(row, month)
		}
		rows = append(rows, row)
	}
	renderTable(headers, rows)
	fmt.Println()
	if q.Hours == 0 {
		fmt.Printf("  %s %s per hour a run takes\n", span(q.HourlyMin, q.HourlyMax), q.Currency)
	} else {
		fmt.Printf("  Estimate: %s %s a month (%d hours), %s %s an hour\n", span(q.TotalMin, q.TotalMax), q.Currency, q.Hours, span(q.HourlyMin, q.HourlyMax), q.Currency)
	}
	fmt.Printf("  Price book: %s\n", q.PriceBook)
	for _, u := range q.Unpriced {
		fmt.Println(mutedStyle.Render(fmt.Sprintf("  %s has no rate in this book yet and is not in the number; it is not free.", u)))
	}
	for _, a := range q.Accrues {
		if a.UnitPrice != "" {
			fmt.Printf("  %s grows on top: %s.\n", a.ResourceType, accrualRate(a, q.Currency))
		}
	}
	fmt.Println(mutedStyle.Render("  Today's rates for the hours it runs; the invoice bills what actually ran."))
	return nil
}

// accrualRate is what one unit of a growing type costs, a month for a
// per-hour unit ("0.0365 EUR per GiB a month") and per unit otherwise
// ("0.10 EUR per GB").
func accrualRate(a client.QuoteAccrual, currency string) string {
	if a.MonthPrice != "" {
		return fmt.Sprintf("%s %s per %s a month", a.MonthPrice, currency, accrualUnit(a.Unit))
	}
	return fmt.Sprintf("%s %s per %s", a.UnitPrice, currency, accrualUnit(a.Unit))
}

// accrualUnit is the quantity a rate is per, without the hour a month folds in.
func accrualUnit(unit string) string {
	switch unit {
	case "gib-hour":
		return "GiB"
	case "gb":
		return "GB"
	}
	return unit
}

// firstInt32 is the bound a scale names, or the one the app keeps.
func firstInt32(named *int32, kept int32) *int32 {
	if named != nil {
		return named
	}
	return &kept
}
