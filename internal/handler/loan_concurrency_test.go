package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"Library-Management-Backend/internal/models"
	"Library-Management-Backend/internal/repository"
)

// This file covers the invariants the loan service must hold under
// concurrency and retries, all driven through the real HTTP router backed
// by in-memory SQLite (no external services):
//
//   - racing borrows for the last copy: exactly one wins, the rest get 409
//     and leave no partial state behind;
//   - racing (and retried) returns of one loan: only one copy is ever
//     released, repeat returns get 409;
//   - overdue/active/returned filtering reflects real time at query time,
//     with returned always winning over overdue;
//   - paginated list totalItems always matches the rows actually returned.

// ---- seeding helpers (below the HTTP API, for data the API can't make) ----

func seedAuthorAndBook(t *testing.T, store *repository.Store, title string, copies int) (authorID, bookID int64) {
	t.Helper()
	ctx := context.Background()
	author := &models.Author{Name: title + " Author"}
	if err := store.Authors.Create(ctx, author); err != nil {
		t.Fatalf("create author: %v", err)
	}
	book := &models.Book{Title: title, AuthorID: author.ID, TotalCopies: copies}
	if err := store.Books.Create(ctx, book); err != nil {
		t.Fatalf("create book: %v", err)
	}
	return author.ID, book.ID
}

func seedBorrowers(t *testing.T, store *repository.Store, n int) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := make([]int64, n)
	for i := 0; i < n; i++ {
		b := &models.Borrower{Name: fmt.Sprintf("Borrower %d", i), Email: fmt.Sprintf("borrower-%d@example.com", i)}
		if err := store.Borrowers.Create(ctx, b); err != nil {
			t.Fatalf("create borrower %d: %v", i, err)
		}
		ids[i] = b.ID
	}
	return ids
}

// seedLoan inserts a loan row directly. returnedAt nil means still checked
// out; non-nil loans are marked returned via MarkReturned (Create itself
// never writes returned_at).
func seedLoan(t *testing.T, store *repository.Store, bookID, borrowerID int64, borrowedAt, dueAt time.Time, returnedAt *time.Time) *models.Loan {
	t.Helper()
	ctx := context.Background()
	l := &models.Loan{BookID: bookID, BorrowerID: borrowerID, BorrowedAt: borrowedAt, DueAt: dueAt}
	if err := store.Loans.Create(ctx, l); err != nil {
		t.Fatalf("seed loan: %v", err)
	}
	if returnedAt != nil {
		if err := store.Loans.MarkReturned(ctx, l.ID, *returnedAt); err != nil {
			t.Fatalf("mark seeded loan returned: %v", err)
		}
		l.ReturnedAt = returnedAt
	}
	return l
}

// loanCounts returns (total rows for the book, rows still checked out).
// The checked-out count must always equal totalCopies-availableCopies:
// every unreturned loan holds exactly one copy and vice versa.
func loanCounts(t *testing.T, store *repository.Store, bookID int64) (total, unreturned int) {
	t.Helper()
	loans, _, err := store.Loans.List(context.Background(), repository.LoanFilter{BookID: bookID}, 100000, 0)
	if err != nil {
		t.Fatalf("list loans for invariant check: %v", err)
	}
	for _, l := range loans {
		total++
		if l.ReturnedAt == nil {
			unreturned++
		}
	}
	return total, unreturned
}

// ---- HTTP response decoding ----

type loanListEnvelope struct {
	Data []struct {
		ID     int64             `json:"id"`
		BookID int64             `json:"bookId"`
		Status models.LoanStatus `json:"status"`
	} `json:"data"`
	Meta struct {
		Pagination struct {
			Page       int `json:"page"`
			PageSize   int `json:"pageSize"`
			TotalItems int `json:"totalItems"`
			TotalPages int `json:"totalPages"`
		} `json:"pagination"`
	} `json:"meta"`
}

func getLoans(t *testing.T, r http.Handler, path string) (int, loanListEnvelope) {
	t.Helper()
	rr := doRequest(t, r, http.MethodGet, path, "", nil)
	var env loanListEnvelope
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode loan list from %s: %v body=%s", path, err, rr.Body.String())
		}
	}
	return rr.Code, env
}

func borrowBody(bookID, borrowerID int64) map[string]any {
	return map[string]any{"bookId": bookID, "borrowerId": borrowerID}
}

// ---- concurrent borrowing ----

// TestConcurrentBorrow_SingleCopy is the headline race: many readers ask
// for the one remaining copy at once. Exactly one request may succeed;
// every other must get 409, availableCopies must never go negative, and
// the failed requests must not have inserted any loan rows.
func TestConcurrentBorrow_SingleCopy(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)
	_, bookID := seedAuthorAndBook(t, store, "Last Copy Race", 1)
	borrowers := seedBorrowers(t, store, 20)

	const n = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[i]))
			statuses[i] = rr.Code
		}(i)
	}
	close(start)
	wg.Wait()

	var created, conflicts, other int
	for _, code := range statuses {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			other++
		}
	}
	if created != 1 {
		t.Errorf("exactly one borrow must succeed, got %d successes (conflicts=%d other=%d)", created, conflicts, other)
	}
	if conflicts != n-1 {
		t.Errorf("the losing %d requests must get 409, got %d conflicts (other=%d)", n-1, conflicts, other)
	}
	if other != 0 {
		t.Errorf("no request may fail with a non-409 status (500/429/...), saw %d", other)
	}

	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if book.AvailableCopies < 0 {
		t.Errorf("availableCopies must never be negative, got %d", book.AvailableCopies)
	}
	if book.AvailableCopies != 0 {
		t.Errorf("the only copy is now checked out, expected availableCopies=0, got %d", book.AvailableCopies)
	}

	total, unreturned := loanCounts(t, store, bookID)
	if total != 1 {
		t.Errorf("failed borrows must leave no loan rows behind: expected 1 loan total, got %d", total)
	}
	// One unreturned loan must correspond to exactly one decremented copy —
	// no "loan without a decrement", no "decrement without a loan".
	if unreturned != book.TotalCopies-book.AvailableCopies {
		t.Errorf("invariant broken: %d unreturned loans but %d copies checked out", unreturned, book.TotalCopies-book.AvailableCopies)
	}
}

// TestConcurrentBorrow_MultipleCopies generalizes the race to K copies and
// N>K contenders: precisely K succeed, N-K get 409, and the copy/loan
// invariant holds for every copy.
func TestConcurrentBorrow_MultipleCopies(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)
	const copies = 3
	_, bookID := seedAuthorAndBook(t, store, "Three Copy Race", copies)
	const n = 12
	borrowers := seedBorrowers(t, store, n)

	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[i]))
			statuses[i] = rr.Code
		}(i)
	}
	close(start)
	wg.Wait()

	var created, conflicts, other int
	for _, code := range statuses {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			other++
		}
	}
	if created != copies {
		t.Errorf("expected exactly %d successful borrows, got %d", copies, created)
	}
	if conflicts != n-copies {
		t.Errorf("expected %d conflicts, got %d", n-copies, conflicts)
	}
	if other != 0 {
		t.Errorf("unexpected non-409 failures: %d", other)
	}

	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if book.AvailableCopies != 0 {
		t.Errorf("all copies checked out: expected available=0, got %d", book.AvailableCopies)
	}
	total, unreturned := loanCounts(t, store, bookID)
	if total != copies {
		t.Errorf("expected %d loan rows, got %d", copies, total)
	}
	if unreturned != book.TotalCopies-book.AvailableCopies {
		t.Errorf("invariant broken: %d unreturned loans vs %d copies out", unreturned, book.TotalCopies-book.AvailableCopies)
	}
}

// TestBorrow_ExhaustedReturns409AndNoRecord is the sequential counterpart:
// once a single-copy book is checked out, further borrows get 409 and must
// not create rows or push the count negative.
func TestBorrow_ExhaustedReturns409AndNoRecord(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)
	_, bookID := seedAuthorAndBook(t, store, "Exhausted Book", 1)
	borrowers := seedBorrowers(t, store, 3)

	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[0])); rr.Code != http.StatusCreated {
		t.Fatalf("first borrow should succeed, got %d: %s", rr.Code, rr.Body.String())
	}
	for i := 1; i < len(borrowers); i++ {
		if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[i])); rr.Code != http.StatusConflict {
			t.Errorf("borrower %d: expected 409 on exhausted book, got %d", i, rr.Code)
		}
	}

	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if book.AvailableCopies != 0 {
		t.Errorf("available must stay 0 (never negative), got %d", book.AvailableCopies)
	}
	total, _ := loanCounts(t, store, bookID)
	if total != 1 {
		t.Errorf("only the successful borrow may have a row, got %d loans", total)
	}
}

// ---- concurrent / repeated returns ----

// TestConcurrentReturn_DoubleReturn fires many return requests for one
// loan simultaneously. Only one may release the copy; the rest get 409 and
// must not increment availableCopies a second time.
func TestConcurrentReturn_DoubleReturn(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)
	_, bookID := seedAuthorAndBook(t, store, "Double Return Race", 1)
	borrowers := seedBorrowers(t, store, 1)

	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[0]))
	if rr.Code != http.StatusCreated {
		t.Fatalf("seed borrow failed: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created loan: %v", err)
	}
	loanID := created.Data.ID

	const n = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			res := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil)
			statuses[i] = res.Code
		}(i)
	}
	close(start)
	wg.Wait()

	var ok, conflicts, other int
	for _, code := range statuses {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflicts++
		default:
			other++
		}
	}
	if ok != 1 {
		t.Errorf("exactly one return may succeed, got %d", ok)
	}
	if conflicts != n-1 {
		t.Errorf("the other %d returns must get 409, got %d", n-1, conflicts)
	}
	if other != 0 {
		t.Errorf("unexpected non-409 return failures: %d", other)
	}

	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	// The single copy is released exactly once: must return to 1, never 2.
	if book.AvailableCopies != 1 {
		t.Errorf("expected availableCopies restored to 1 (no double release), got %d", book.AvailableCopies)
	}
	loan, err := store.Loans.GetByID(context.Background(), loanID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if loan.ReturnedAt == nil {
		t.Error("loan should be marked returned")
	}
	_, unreturned := loanCounts(t, store, bookID)
	if unreturned != 0 {
		t.Errorf("no copies should remain checked out, got %d unreturned loans", unreturned)
	}
}

// TestReturn_AlreadyReturned_Retry covers the retry path deterministically:
// a second (and third) return of the same loan gets 409 and never releases
// another copy.
func TestReturn_AlreadyReturned_Retry(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)
	_, bookID := seedAuthorAndBook(t, store, "Retried Return", 1)
	borrowers := seedBorrowers(t, store, 1)

	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowers[0]))
	if rr.Code != http.StatusCreated {
		t.Fatalf("seed borrow failed: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	loanID := created.Data.ID

	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil); rr.Code != http.StatusOK {
		t.Fatalf("first return should be 200, got %d", rr.Code)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil); rr.Code != http.StatusConflict {
			t.Errorf("repeat return %d: expected 409, got %d", attempt, rr.Code)
		}
	}

	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if book.AvailableCopies != 1 {
		t.Errorf("repeated returns must not release the copy twice: expected 1, got %d", book.AvailableCopies)
	}
}

// ---- overdue filtering ----

// TestListLoans_OverdueFiltering drives every status combination over HTTP:
// an overdue-but-unreturned loan is "overdue" not "active"; a returned loan
// is "returned" even if its due date has passed; and the derived status in
// each row agrees with the filter that returned it.
func TestListLoans_OverdueFiltering(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	_, bookID := seedAuthorAndBook(t, store, "Due Date Book", 4)
	borrowers := seedBorrowers(t, store, 4)
	ctx := context.Background()
	now := time.Now().UTC()

	active := seedLoan(t, store, bookID, borrowers[0], now.Add(-2*time.Hour), now.Add(24*time.Hour), nil)
	overdue := seedLoan(t, store, bookID, borrowers[1], now.Add(-72*time.Hour), now.Add(-1*time.Hour), nil)
	returnedOnTime := seedLoan(t, store, bookID, borrowers[2], now.Add(-24*time.Hour), now.Add(24*time.Hour), &now)
	pastDue := now.Add(-48 * time.Hour)
	returnedLate := seedLoan(t, store, bookID, borrowers[3], now.Add(-96*time.Hour), now.Add(-48*time.Hour), &pastDue)

	// Sanity: the model's derived status is what the API must surface.
	if got := overdue.Status(now); got != models.LoanStatusOverdue {
		t.Fatalf("overdue loan derives %s, want overdue", got)
	}
	if got := returnedLate.Status(now); got != models.LoanStatusReturned {
		t.Fatalf("a returned loan must derive returned regardless of due date, got %s", got)
	}

	cases := []struct {
		name       string
		path       string
		wantTotal  int
		wantIDs    map[int64]bool
		wantStatus models.LoanStatus
	}{
		{"active", "/api/v1/loans?status=active", 1, map[int64]bool{active.ID: true}, models.LoanStatusActive},
		{"overdue", "/api/v1/loans?status=overdue", 1, map[int64]bool{overdue.ID: true}, models.LoanStatusOverdue},
		{"returned", "/api/v1/loans?status=returned", 2, map[int64]bool{returnedOnTime.ID: true, returnedLate.ID: true}, models.LoanStatusReturned},
		{"all", "/api/v1/loans", 4, map[int64]bool{active.ID: true, overdue.ID: true, returnedOnTime.ID: true, returnedLate.ID: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, env := getLoans(t, r, tc.path)
			if code != http.StatusOK {
				t.Fatalf("expected 200, got %d", code)
			}
			if env.Meta.Pagination.TotalItems != tc.wantTotal {
				t.Errorf("totalItems=%d, want %d", env.Meta.Pagination.TotalItems, tc.wantTotal)
			}
			if len(env.Data) != tc.wantTotal {
				t.Errorf("returned %d rows, want %d (count and list must agree)", len(env.Data), tc.wantTotal)
			}
			gotIDs := map[int64]bool{}
			for _, item := range env.Data {
				gotIDs[item.ID] = true
				if tc.wantStatus != "" && item.Status != tc.wantStatus {
					t.Errorf("loan %d in %s list reports status %q", item.ID, tc.name, item.Status)
				}
			}
			if len(gotIDs) != len(tc.wantIDs) {
				t.Fatalf("id set mismatch: got %v want %v", gotIDs, tc.wantIDs)
			}
			for id := range tc.wantIDs {
				if !gotIDs[id] {
					t.Errorf("expected loan %d in %s results, got %v", id, tc.name, gotIDs)
				}
			}
		})
	}

	// Cross-check the overdue filter against the database directly.
	_, dbTotal, err := store.Loans.List(ctx, repository.LoanFilter{Status: models.LoanStatusOverdue}, 100, 0)
	if err != nil {
		t.Fatalf("repository overdue list: %v", err)
	}
	if dbTotal != 1 {
		t.Errorf("repository sees %d overdue loans, want 1", dbTotal)
	}
}

// ---- pagination consistency ----

// TestListLoans_PaginationTotalMatchesRows seeds more loans than one page
// and walks every page: totalItems must stay constant and equal the number
// of rows across all pages, with no duplicates or gaps.
func TestListLoans_PaginationTotalMatchesRows(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	const total = 15
	_, bookID := seedAuthorAndBook(t, store, "Paged Book", total)
	borrowers := seedBorrowers(t, store, total)
	now := time.Now().UTC()
	for i := 0; i < total; i++ {
		seedLoan(t, store, bookID, borrowers[i], now, now.Add(24*time.Hour), nil)
	}

	const pageSize = 5
	seen := map[int64]bool{}
	var reportedTotal, reportedPages int
	for page := 1; page <= 4; page++ {
		path := fmt.Sprintf("/api/v1/loans?page=%d&pageSize=%d", page, pageSize)
		code, env := getLoans(t, r, path)
		if code != http.StatusOK {
			t.Fatalf("page %d: expected 200, got %d", page, code)
		}
		if page == 1 {
			reportedTotal = env.Meta.Pagination.TotalItems
			reportedPages = env.Meta.Pagination.TotalPages
			if reportedTotal != total {
				t.Errorf("totalItems=%d, want %d", reportedTotal, total)
			}
			if reportedPages != 3 {
				t.Errorf("totalPages=%d, want 3", reportedPages)
			}
		} else if env.Meta.Pagination.TotalItems != reportedTotal {
			t.Errorf("totalItems changed between pages: page1=%d page%d=%d", reportedTotal, page, env.Meta.Pagination.TotalItems)
		}

		wantLen := pageSize
		if page == 4 {
			wantLen = 0 // past the last page
		}
		if len(env.Data) != wantLen {
			t.Errorf("page %d returned %d rows, want %d", page, len(env.Data), wantLen)
		}
		for _, item := range env.Data {
			if seen[item.ID] {
				t.Errorf("loan %d appeared on more than one page", item.ID)
			}
			seen[item.ID] = true
		}
	}
	if len(seen) != total {
		t.Errorf("paging covered %d distinct loans, want %d", len(seen), total)
	}

	// A filter that matches nothing still reports a coherent empty page:
	// totalItems 0 and an empty list (not a stale count).
	code, empty := getLoans(t, r, "/api/v1/loans?status=overdue&pageSize=5")
	if code != http.StatusOK {
		t.Fatalf("empty filter: expected 200, got %d", code)
	}
	if empty.Meta.Pagination.TotalItems != 0 || len(empty.Data) != 0 {
		t.Errorf("empty filter must report totalItems=0 and no rows, got total=%d rows=%d",
			empty.Meta.Pagination.TotalItems, len(empty.Data))
	}
}

// TestListLoans_PaginationConsistentUnderConcurrentWrites hammers the list
// endpoint while borrows/returns commit continuously. Because the count and
// the page SELECT run in one snapshot transaction, every individual
// response must be self-consistent: the rows on page 1 equal
// min(pageSize, totalItems). A torn read (count from one instant, rows
// from another) could violate this; the transaction makes it impossible.
func TestListLoans_PaginationConsistentUnderConcurrentWrites(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	token := login(t, r)

	const writers = 8
	const rounds = 6
	const copies = 200 // far more than the writers can hold at once -> borrows never exhaust
	_, bookID := seedAuthorAndBook(t, store, "Concurrent List Book", copies)
	borrowers := seedBorrowers(t, store, writers*rounds)

	start := make(chan struct{})
	var writerWG, readerWG sync.WaitGroup
	var failuresMu sync.Mutex
	var failures []string
	addFailure := func(format string, args ...any) {
		failuresMu.Lock()
		failures = append(failures, fmt.Sprintf(format, args...))
		failuresMu.Unlock()
	}

	// Writers each own a disjoint set of borrowers/loans, so they never
	// double-return each other's loans; they borrow then immediately return.
	writerWG.Add(writers)
	for w := 0; w < writers; w++ {
		go func(w int) {
			defer writerWG.Done()
			<-start
			for k := 0; k < rounds; k++ {
				borrowerID := borrowers[w*rounds+k]
				rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token, borrowBody(bookID, borrowerID))
				if rr.Code != http.StatusCreated {
					addFailure("writer %d round %d: borrow status %d", w, k, rr.Code)
					continue
				}
				var created struct {
					Data struct {
						ID int64 `json:"id"`
					} `json:"data"`
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
					addFailure("writer %d: decode loan: %v", w, err)
					continue
				}
				if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(created.Data.ID)+"/return", token, nil); rr.Code != http.StatusOK {
					addFailure("writer %d round %d: return status %d", w, k, rr.Code)
				}
			}
		}(w)
	}

	// Readers assert per-response coherence for both the unfiltered and the
	// active-only list while writes are in flight.
	const readers = 4
	const readsEach = 25
	readerWG.Add(readers)
	for rd := 0; rd < readers; rd++ {
		go func(rd int) {
			defer readerWG.Done()
			<-start
			paths := []string{"/api/v1/loans?page=1&pageSize=10", "/api/v1/loans?status=active&page=1&pageSize=10"}
			for k := 0; k < readsEach; k++ {
				path := paths[k%len(paths)]
				code, env := getLoans(t, r, path)
				if code != http.StatusOK {
					addFailure("reader %d: status %d for %s", rd, code, path)
					continue
				}
				wantRows := env.Meta.Pagination.TotalItems
				if wantRows > 10 {
					wantRows = 10
				}
				if len(env.Data) != wantRows {
					addFailure("torn read on %s: totalItems=%d but page returned %d rows", path, env.Meta.Pagination.TotalItems, len(env.Data))
				}
			}
		}(rd)
	}

	close(start)
	writerWG.Wait()
	readerWG.Wait()

	for _, f := range failures {
		t.Error(f)
	}

	// After the dust settles, every writer returned what it borrowed, so the
	// catalog is fully restored and no copy is left unaccounted for.
	book, err := store.Books.GetByID(context.Background(), bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if book.AvailableCopies != copies {
		t.Errorf("expected all %d copies restored, available=%d", copies, book.AvailableCopies)
	}
	totalLoans, unreturned := loanCounts(t, store, bookID)
	if totalLoans != writers*rounds {
		t.Errorf("expected %d loan rows, got %d", writers*rounds, totalLoans)
	}
	if unreturned != 0 {
		t.Errorf("all loans should be returned, but %d are still out", unreturned)
	}
	if unreturned != book.TotalCopies-book.AvailableCopies {
		t.Errorf("invariant broken: %d unreturned vs %d copies out", unreturned, book.TotalCopies-book.AvailableCopies)
	}

	// A final quiescent full walk must be internally consistent end to end.
	code, env := getLoans(t, r, "/api/v1/loans?page=1&pageSize=20")
	if code != http.StatusOK {
		t.Fatalf("final list: expected 200, got %d", code)
	}
	if env.Meta.Pagination.TotalItems != totalLoans {
		t.Errorf("final totalItems=%d, want %d", env.Meta.Pagination.TotalItems, totalLoans)
	}
}
