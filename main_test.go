package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func newTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}

func do(t *testing.T, a *app, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, bytes.NewBufferString(body))
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, r)
	return rr
}

func codeOf(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("bad json %q: %v", rr.Body.String(), err)
	}
	return m
}

func mustCreateVolunteer(t *testing.T, a *app, name string) int {
	rr := do(t, a, http.MethodPost, "/api/volunteers", `{"name":"`+name+`","actor":"tester","payload":{"phone":"13800000000"}}`)
	if rr.Code != 201 {
		t.Fatalf("create volunteer=%d %s", rr.Code, rr.Body.String())
	}
	m := codeOf(t, rr)
	return int(m["data"].(map[string]any)["id"].(float64))
}

func mustCreateItem(t *testing.T, a *app, name string, points, stock int, enabled bool) int {
	body := `{"name":"` + name + `","required_points":` + strconv.Itoa(points) + `,"stock":` + strconv.Itoa(stock) + `,"enabled":` + boolStr(enabled) + `,"note":"测试","actor":"admin"}`
	rr := do(t, a, http.MethodPost, "/api/exchange_items", body)
	if rr.Code != 201 {
		t.Fatalf("create item=%d %s", rr.Code, rr.Body.String())
	}
	m := codeOf(t, rr)
	return int(m["data"].(map[string]any)["id"].(float64))
}

func grantPoints(t *testing.T, a *app, volunteerID, points int) {
	rr := do(t, a, http.MethodPost, "/api/actions/grant_points", `{"actor":"admin","target_id":`+strconv.Itoa(volunteerID)+`,"points":`+strconv.Itoa(points)+`,"note":"奖励"}`)
	if rr.Code != 200 {
		t.Fatalf("grant_points=%d %s", rr.Code, rr.Body.String())
	}
}

func applyExchange(t *testing.T, a *app, volunteerID, itemID int) int {
	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(volunteerID)+`,"item_id":`+strconv.Itoa(itemID)+`,"note":"兑换"}`)
	if rr.Code != 201 {
		t.Fatalf("apply exchange=%d %s", rr.Code, rr.Body.String())
	}
	m := codeOf(t, rr)
	return int(m["data"].(map[string]any)["id"].(float64))
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestUpgradeMigratesLegacyPointsIntoBalance(t *testing.T) {
	dbPath := t.TempDir() + "/legacy.db"
	legacyDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = legacyDB.Exec(`CREATE TABLE records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err = legacyDB.Exec(`INSERT INTO records(id,kind,name,status,payload) VALUES(10,'volunteers','老志愿者','active','{}'),(11,'points','历史积分一','active','{"volunteer_id":10,"amount":80}'),(12,'points','历史积分二','active','{"target_id":10,"points":70}')`); err != nil {
		t.Fatal(err)
	}
	if err = legacyDB.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DB_PATH", dbPath)
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	if got := balanceOf(t, a, 10); got != 150 {
		t.Fatalf("migrated balance=%d, want 150", got)
	}
	if err = a.migrate(); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if got := balanceOf(t, a, 10); got != 150 {
		t.Fatalf("balance after repeat migration=%d, want 150", got)
	}
	itemID := mustCreateItem(t, a, "历史积分可兑物品", 120, 1, true)
	applyExchange(t, a, 10, itemID)
	if got := balanceOf(t, a, 10); got != 30 {
		t.Fatalf("balance after exchange=%d, want 30", got)
	}
}

func TestExchangeItemCRUD(t *testing.T) {
	a := newTestApp(t)

	// create
	id := mustCreateItem(t, a, "志愿T恤", 100, 10, true)
	if id == 0 {
		t.Fatal("expected nonzero item id")
	}

	// detail
	rr := do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(id), "")
	if rr.Code != 200 {
		t.Fatalf("detail=%d %s", rr.Code, rr.Body.String())
	}
	m := codeOf(t, rr)
	d := m["data"].(map[string]any)
	if d["name"] != "志愿T恤" || d["required_points"].(float64) != 100 || d["stock"].(float64) != 10 {
		t.Fatalf("unexpected detail %v", d)
	}
	if d["enabled"] != true {
		t.Fatalf("expected enabled true, got %v", d["enabled"])
	}

	// list
	rr = do(t, a, http.MethodGet, "/api/exchange_items?q=T恤", "")
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte("志愿T恤")) {
		t.Fatalf("list failed: %d %s", rr.Code, rr.Body.String())
	}

	// update
	rr = do(t, a, http.MethodPatch, "/api/exchange_items/"+strconv.Itoa(id), `{"name":"志愿帽子","required_points":50,"stock":5,"enabled":false,"note":"更新","actor":"admin"}`)
	if rr.Code != 200 {
		t.Fatalf("update=%d %s", rr.Code, rr.Body.String())
	}
	rr = do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(id), "")
	d = codeOf(t, rr)["data"].(map[string]any)
	if d["name"] != "志愿帽子" || d["required_points"].(float64) != 50 || d["stock"].(float64) != 5 {
		t.Fatalf("update not applied %v", d)
	}
	if d["enabled"] != false {
		t.Fatalf("expected disabled, got %v", d["enabled"])
	}

	// archive
	rr = do(t, a, http.MethodDelete, "/api/exchange_items/"+strconv.Itoa(id)+"?actor=admin", "")
	if rr.Code != 200 {
		t.Fatalf("archive=%d %s", rr.Code, rr.Body.String())
	}
	rr = do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(id), "")
	if rr.Code != 404 {
		t.Fatalf("expected 404 after archive, got %d", rr.Code)
	}
}

func TestExchangeItemValidation(t *testing.T) {
	a := newTestApp(t)
	cases := []struct {
		body string
	}{
		{`{"required_points":10,"stock":1,"actor":"admin"}`},                                                      // missing name
		{`{"name":"","required_points":10,"stock":1,"actor":"admin"}`},                                            // empty name
		{`{"name":"x","required_points":0,"stock":1,"actor":"admin"}`},                                            // required_points <= 0
		{`{"name":"x","required_points":-5,"stock":1,"actor":"admin"}`},                                           // required_points negative
		{`{"name":"x","required_points":10,"stock":-1,"actor":"admin"}`},                                          // stock negative
		{`{"name":"x","required_points":10,"stock":1,"note":"` + strings.Repeat("n", 201) + `","actor":"admin"}`}, // note too long
	}
	for i, c := range cases {
		rr := do(t, a, http.MethodPost, "/api/exchange_items", c.body)
		if rr.Code != 400 {
			t.Fatalf("case %d: expected 400, got %d %s (body=%s)", i, rr.Code, rr.Body.String(), c.body)
		}
	}
}

func TestApplyExchangeSuccess(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "张三")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)

	rid := applyExchange(t, a, vid, item)

	// stock decremented
	rr := do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(item), "")
	d := codeOf(t, rr)["data"].(map[string]any)
	if d["stock"].(float64) != 2 {
		t.Fatalf("expected stock 2, got %v", d["stock"])
	}

	// points decremented to 400
	bal := balanceOf(t, a, vid)
	if bal != 400 {
		t.Fatalf("expected balance 400, got %d", bal)
	}

	// record is pending
	rr = do(t, a, http.MethodGet, "/api/exchange_records/"+strconv.Itoa(rid), "")
	d = codeOf(t, rr)["data"].(map[string]any)
	if d["status"] != "pending" || d["points_cost"].(float64) != 100 {
		t.Fatalf("unexpected record %v", d)
	}
}

func balanceOf(t *testing.T, a *app, vid int) int {
	t.Helper()
	var bal int
	err := a.db.QueryRow(`SELECT balance FROM point_balances WHERE volunteer_id=?`, vid).Scan(&bal)
	if err != nil {
		return 0
	}
	return bal
}

func TestApplyExchangeVolunteerDisabled(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "李四")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)

	// disable volunteer via records update
	rr := do(t, a, http.MethodPatch, "/api/volunteers/"+strconv.Itoa(vid), `{"name":"李四","status":"inactive","payload":{},"actor":"admin"}`)
	if rr.Code != 200 {
		t.Fatalf("disable volunteer=%d %s", rr.Code, rr.Body.String())
	}
	rr = do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("volunteer_disabled")) {
		t.Fatalf("expected volunteer_disabled, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeVolunteerArchived(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "王五")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)

	rr := do(t, a, http.MethodDelete, "/api/volunteers/"+strconv.Itoa(vid)+"?actor=admin", "")
	if rr.Code != 200 {
		t.Fatalf("archive volunteer=%d %s", rr.Code, rr.Body.String())
	}
	rr = do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 404 || !bytes.Contains(rr.Body.Bytes(), []byte("volunteer_not_found")) {
		t.Fatalf("expected volunteer_not_found, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeItemDisabled(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "赵六")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, false)

	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("item_disabled")) {
		t.Fatalf("expected item_disabled, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeOutOfStock(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "钱七")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 0, true)

	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 409 || !bytes.Contains(rr.Body.Bytes(), []byte("out_of_stock")) {
		t.Fatalf("expected out_of_stock, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeInsufficientPoints(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "孙八")
	grantPoints(t, a, vid, 50)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)

	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 409 || !bytes.Contains(rr.Body.Bytes(), []byte("insufficient_points")) {
		t.Fatalf("expected insufficient_points, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeVolunteerNotFound(t *testing.T) {
	a := newTestApp(t)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":9999,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 404 || !bytes.Contains(rr.Body.Bytes(), []byte("volunteer_not_found")) {
		t.Fatalf("expected volunteer_not_found, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeItemNotFound(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "周九")
	grantPoints(t, a, vid, 500)
	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":9999}`)
	if rr.Code != 404 || !bytes.Contains(rr.Body.Bytes(), []byte("item_not_found")) {
		t.Fatalf("expected item_not_found, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestApplyExchangeMissingIDs(t *testing.T) {
	a := newTestApp(t)
	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin"}`)
	if rr.Code != 400 {
		t.Fatalf("expected 400, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestDuplicatePendingBlocked(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "吴十")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 5, true)

	rid := applyExchange(t, a, vid, item)
	if rid == 0 {
		t.Fatal("first apply failed")
	}
	// second pending for same volunteer+item must be rejected
	rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
	if rr.Code != 409 || !bytes.Contains(rr.Body.Bytes(), []byte("pending_exists")) {
		t.Fatalf("expected pending_exists, got %d %s", rr.Code, rr.Body.String())
	}
	// stock only decremented once
	rr = do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(item), "")
	if codeOf(t, rr)["data"].(map[string]any)["stock"].(float64) != 4 {
		t.Fatalf("stock should be 4 after one successful apply")
	}
}

func TestIssueExchange(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "郑一")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rid := applyExchange(t, a, vid, item)

	rr := do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/issue", `{"actor":"admin","note":"已发放"}`)
	if rr.Code != 200 {
		t.Fatalf("issue=%d %s", rr.Code, rr.Body.String())
	}
	rr = do(t, a, http.MethodGet, "/api/exchange_records/"+strconv.Itoa(rid), "")
	d := codeOf(t, rr)["data"].(map[string]any)
	if d["status"] != "issued" {
		t.Fatalf("expected issued, got %v", d["status"])
	}
	// issuing again -> conflict
	rr = do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/issue", `{"actor":"admin"}`)
	if rr.Code != 409 {
		t.Fatalf("expected 409 on re-issue, got %d", rr.Code)
	}
}

func TestCancelExchangeRestores(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "冯二")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rid := applyExchange(t, a, vid, item)

	// before cancel: stock 2, balance 400
	if got := balanceOf(t, a, vid); got != 400 {
		t.Fatalf("balance before cancel=%d", got)
	}
	rr := do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/cancel", `{"actor":"admin","note":"取消"}`)
	if rr.Code != 200 {
		t.Fatalf("cancel=%d %s", rr.Code, rr.Body.String())
	}
	// after cancel: stock restored to 3, balance restored to 500
	if got := balanceOf(t, a, vid); got != 500 {
		t.Fatalf("balance after cancel=%d, want 500", got)
	}
	rr = do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(item), "")
	if codeOf(t, rr)["data"].(map[string]any)["stock"].(float64) != 3 {
		t.Fatalf("stock not restored to 3")
	}
	rr = do(t, a, http.MethodGet, "/api/exchange_records/"+strconv.Itoa(rid), "")
	if codeOf(t, rr)["data"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("expected cancelled status")
	}
}

func TestCancelledAllowsReapply(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "陈三")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rid := applyExchange(t, a, vid, item)
	if rr := do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/cancel", `{"actor":"admin"}`); rr.Code != 200 {
		t.Fatalf("cancel=%d %s", rr.Code, rr.Body.String())
	}
	// can reapply after cancel
	rid2 := applyExchange(t, a, vid, item)
	if rid2 == 0 {
		t.Fatal("reapply after cancel failed")
	}
}

func TestIssuedCannotCancel(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "褚四")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rid := applyExchange(t, a, vid, item)
	if rr := do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/issue", `{"actor":"admin"}`); rr.Code != 200 {
		t.Fatalf("issue=%d %s", rr.Code, rr.Body.String())
	}
	rr := do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/cancel", `{"actor":"admin"}`)
	if rr.Code != 409 || !bytes.Contains(rr.Body.Bytes(), []byte("invalid_status_transition")) {
		t.Fatalf("expected invalid_status_transition, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestIssueCancelNotFound(t *testing.T) {
	a := newTestApp(t)
	if rr := do(t, a, http.MethodPost, "/api/exchange_records/9999/issue", `{"actor":"admin"}`); rr.Code != 404 {
		t.Fatalf("issue notfound=%d %s", rr.Code, rr.Body.String())
	}
	if rr := do(t, a, http.MethodPost, "/api/exchange_records/9999/cancel", `{"actor":"admin"}`); rr.Code != 404 {
		t.Fatalf("cancel notfound=%d %s", rr.Code, rr.Body.String())
	}
}

func TestExchangeRecordsListFilter(t *testing.T) {
	a := newTestApp(t)
	v1 := mustCreateVolunteer(t, a, "V1")
	v2 := mustCreateVolunteer(t, a, "V2")
	grantPoints(t, a, v1, 1000)
	grantPoints(t, a, v2, 1000)
	item1 := mustCreateItem(t, a, "A", 100, 10, true)
	item2 := mustCreateItem(t, a, "B", 200, 10, true)

	r1 := applyExchange(t, a, v1, item1)
	r2 := applyExchange(t, a, v1, item2)
	r3 := applyExchange(t, a, v2, item1)
	_ = r2
	// issue r3, cancel r1
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(r3)+"/issue", `{"actor":"admin"}`)
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(r1)+"/cancel", `{"actor":"admin"}`)

	// filter by volunteer
	rr := do(t, a, http.MethodGet, "/api/exchange_records?volunteer_id="+strconv.Itoa(v1), "")
	items := codeOf(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 records for v1, got %d", len(items))
	}

	// filter by item
	rr = do(t, a, http.MethodGet, "/api/exchange_records?item_id="+strconv.Itoa(item1), "")
	items = codeOf(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 records for item1, got %d", len(items))
	}

	// filter by status
	rr = do(t, a, http.MethodGet, "/api/exchange_records?status=issued", "")
	items = codeOf(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 issued, got %d", len(items))
	}

	// filter by date range (wide)
	rr = do(t, a, http.MethodGet, "/api/exchange_records?date_from=2000-01-01&date_to=2999-12-31", "")
	items = codeOf(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 records in wide range, got %d", len(items))
	}
}

func TestExchangeStats(t *testing.T) {
	a := newTestApp(t)
	v1 := mustCreateVolunteer(t, a, "V1")
	v2 := mustCreateVolunteer(t, a, "V2")
	grantPoints(t, a, v1, 2000)
	grantPoints(t, a, v2, 2000)
	itemA := mustCreateItem(t, a, "热门A", 100, 10, true)
	itemB := mustCreateItem(t, a, "冷门B", 50, 10, true)

	// v1 redeems A twice (issue one, cancel one), B once
	r1 := applyExchange(t, a, v1, itemA)
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(r1)+"/issue", `{"actor":"admin"}`)
	r2 := applyExchange(t, a, v1, itemA) // allowed now that r1 is no longer pending
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(r2)+"/cancel", `{"actor":"admin"}`)
	applyExchange(t, a, v1, itemB)
	// v2 redeems A once
	applyExchange(t, a, v2, itemA)

	rr := do(t, a, http.MethodGet, "/api/stats", "")
	if rr.Code != 200 {
		t.Fatalf("stats=%d %s", rr.Code, rr.Body.String())
	}
	m := codeOf(t, rr)["data"].(map[string]any)
	ex := m["exchange"].(map[string]any)

	// points consumed = non-cancelled records: r1(issued,100) + B(pending,50) + v2A(pending,100) = 250
	if ex["points_consumed"].(float64) != 250 {
		t.Fatalf("points_consumed=%v, want 250", ex["points_consumed"])
	}
	// total non-cancelled records = 3
	if ex["total_records"].(float64) != 3 {
		t.Fatalf("total_records=%v, want 3", ex["total_records"])
	}
	// top item should be A with count 2 (r1 issued + v2A; r2 cancelled excluded)
	top := ex["top_items"].([]any)
	first := top[0].(map[string]any)
	if first["name"] != "热门A" || first["count"].(float64) != 2 {
		t.Fatalf("top item=%v, want 热门A count 2", first)
	}
	// records breakdown still present (backward-compat data)
	if _, ok := m["records"]; !ok {
		t.Fatal("expected records breakdown in stats")
	}
}

func TestGrantPointsAccumulates(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "卫五")
	grantPoints(t, a, vid, 100)
	grantPoints(t, a, vid, 250)
	if got := balanceOf(t, a, vid); got != 350 {
		t.Fatalf("expected 350, got %d", got)
	}
	// grant_points without points field -> validation error
	rr := do(t, a, http.MethodPost, "/api/actions/grant_points", `{"actor":"admin","target_id":`+strconv.Itoa(vid)+`}`)
	if rr.Code != 400 {
		t.Fatalf("expected 400 for missing points, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestAuditLogsWritten(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "沈六")
	grantPoints(t, a, vid, 500)
	item := mustCreateItem(t, a, "水杯", 100, 3, true)
	rid := applyExchange(t, a, vid, item)
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/issue", `{"actor":"boss"}`)
	do(t, a, http.MethodPost, "/api/exchange_records/"+strconv.Itoa(rid)+"/cancel", `{"actor":"boss"}`) // will fail (issued)

	// item create + apply + issue must all be logged
	actions := map[string]bool{}
	rows, err := a.db.Query(`SELECT action FROM audit_logs WHERE kind IN ('exchange_items','exchange_records') ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var act string
		_ = rows.Scan(&act)
		actions[act] = true
	}
	rows.Close()
	for _, want := range []string{"create", "apply", "issue"} {
		if !actions[want] {
			t.Errorf("missing audit action %q; have %v", want, actions)
		}
	}
}

// TestConcurrentApplyNoOversell launches N goroutines that all try to redeem
// the single remaining unit of stock. Exactly one must succeed; the others must
// be rejected (out_of_stock or pending_exists), and the stock must never go
// negative.
func TestConcurrentApplyNoOversell(t *testing.T) {
	a := newTestApp(t)
	// distinct volunteers so the pending-duplicate rule does not interfere;
	// only stock is the contended resource here.
	vids := make([]int, 20)
	for i := range vids {
		vids[i] = mustCreateVolunteer(t, a, "V"+strconv.Itoa(i))
		grantPoints(t, a, vids[i], 1000)
	}
	item := mustCreateItem(t, a, "限量", 100, 1, true)

	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, rejected := 0, 0
	start := make(chan struct{})
	for _, vid := range vids {
		wg.Add(1)
		go func(vid int) {
			defer wg.Done()
			<-start
			rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
			mu.Lock()
			defer mu.Unlock()
			if rr.Code == 201 {
				ok++
			} else {
				rejected++
			}
		}(vid)
	}
	close(start)
	wg.Wait()

	if ok != 1 {
		t.Fatalf("expected exactly 1 successful redemption, got %d (rejected=%d)", ok, rejected)
	}
	if ok+rejected != len(vids) {
		t.Fatalf("missing responses: ok=%d rejected=%d total=%d", ok, rejected, len(vids))
	}
	// stock must never be negative
	rr := do(t, a, http.MethodGet, "/api/exchange_items/"+strconv.Itoa(item), "")
	stock := codeOf(t, rr)["data"].(map[string]any)["stock"].(float64)
	if stock != 0 {
		t.Fatalf("expected stock 0 after oversell test, got %v", stock)
	}
}

// TestConcurrentApplyNoDuplicateDeduct uses the SAME volunteer redeeming the
// same item concurrently. At most one pending record may be created and points
// may be deducted at most once.
func TestConcurrentApplyNoDuplicateDeduct(t *testing.T) {
	a := newTestApp(t)
	vid := mustCreateVolunteer(t, a, "独占")
	grantPoints(t, a, vid, 1000)
	item := mustCreateItem(t, a, "热门", 100, 50, true)

	const N = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, rejected := 0, 0
	start := make(chan struct{})
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rr := do(t, a, http.MethodPost, "/api/exchange_records", `{"actor":"admin","volunteer_id":`+strconv.Itoa(vid)+`,"item_id":`+strconv.Itoa(item)+`}`)
			mu.Lock()
			defer mu.Unlock()
			if rr.Code == 201 {
				ok++
			} else {
				rejected++
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok != 1 {
		t.Fatalf("expected exactly 1 successful redemption, got %d", ok)
	}
	// points deducted exactly once: 1000 - 100 = 900
	if got := balanceOf(t, a, vid); got != 900 {
		t.Fatalf("balance=%d, want 900 (deducted more than once?)", got)
	}
	// exactly one pending record
	var pending int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM exchange_records WHERE volunteer_id=? AND item_id=? AND status='pending'`, vid, item).Scan(&pending)
	if pending != 1 {
		t.Fatalf("expected 1 pending record, got %d", pending)
	}
}

func TestExchangeRecordsMethodNotAllowed(t *testing.T) {
	a := newTestApp(t)
	if rr := do(t, a, http.MethodPut, "/api/exchange_records", `{}`); rr.Code != 405 {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
	if rr := do(t, a, http.MethodDelete, "/api/exchange_items", ""); rr.Code != 405 {
		t.Fatalf("expected 405, got %d", rr.Code)
	}
}

func TestIssueAndCancelRejectNonPostWithoutMutation(t *testing.T) {
	a := newTestApp(t)
	volunteerID := mustCreateVolunteer(t, a, "方法校验志愿者")
	grantPoints(t, a, volunteerID, 500)
	itemID := mustCreateItem(t, a, "方法校验物品", 100, 3, true)
	recordID := applyExchange(t, a, volunteerID, itemID)

	for _, action := range []string{"issue", "cancel"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			target := "/api/exchange_records/" + strconv.Itoa(recordID) + "/" + action
			if rr := do(t, a, method, target, `{"actor":"admin"}`); rr.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s status=%d body=%s", method, action, rr.Code, rr.Body.String())
			}
		}
	}
	var status string
	if err := a.db.QueryRow(`SELECT status FROM exchange_records WHERE id=?`, recordID).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("record status=%q err=%v", status, err)
	}
	if got := balanceOf(t, a, volunteerID); got != 400 {
		t.Fatalf("balance changed after rejected methods: %d", got)
	}
	var stock int
	if err := a.db.QueryRow(`SELECT stock FROM exchange_items WHERE id=?`, itemID).Scan(&stock); err != nil || stock != 2 {
		t.Fatalf("stock=%d err=%v", stock, err)
	}
}

func TestExistingAPIStillWorks(t *testing.T) {
	a := newTestApp(t)
	// health
	if rr := do(t, a, http.MethodGet, "/health", ""); rr.Code != 200 {
		t.Fatalf("health=%d", rr.Code)
	}
	// shifts create/list (existing generic resource path)
	if rr := do(t, a, http.MethodPost, "/api/shifts", `{"name":"班次","actor":"t","payload":{"slots":4}}`); rr.Code != 201 {
		t.Fatalf("shifts create=%d %s", rr.Code, rr.Body.String())
	}
	if rr := do(t, a, http.MethodGet, "/api/shifts", ""); rr.Code != 200 {
		t.Fatalf("shifts list=%d", rr.Code)
	}
	// unknown action still 404
	if rr := do(t, a, http.MethodPost, "/api/actions/nope", `{"actor":"a","target_id":1}`); rr.Code != 404 {
		t.Fatalf("unknown action=%d", rr.Code)
	}
}
