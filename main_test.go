package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}

func doReq(t *testing.T, a *app, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func decode(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %s: %v body=%s", rr.Result().Status, err, rr.Body.String())
	}
	return m
}

func assertStatus(t *testing.T, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want {
		t.Fatalf("status=%d want=%d body=%s", rr.Code, want, rr.Body.String())
	}
}

// createVolunteer inserts a volunteer record and returns its id.
func createVolunteer(t *testing.T, a *app, name string) int {
	t.Helper()
	rr := doReq(t, a, http.MethodPost, "/api/volunteers", `{"name":"`+name+`","actor":"admin","payload":{"phone":"13800000000"}}`)
	assertStatus(t, rr, 201)
	return int(decode(t, rr)["data"].(map[string]any)["id"].(float64))
}

// createShift inserts a shift record with the given time window and returns its id.
func createShift(t *testing.T, a *app, name string, start, end time.Time, slots int) int {
	t.Helper()
	payload := map[string]any{"slots": slots, "start_at": start.Format(time.RFC3339), "end_at": end.Format(time.RFC3339)}
	b, _ := json.Marshal(payload)
	body := `{"name":"` + name + `","actor":"admin","payload":` + string(b) + `}`
	rr := doReq(t, a, http.MethodPost, "/api/shifts", body)
	assertStatus(t, rr, 201)
	return int(decode(t, rr)["data"].(map[string]any)["id"].(float64))
}

// assignVolunteer runs the assign_shift action and returns the assignment id.
func assignVolunteer(t *testing.T, a *app, shiftID, volID int) int {
	t.Helper()
	rr := doReq(t, a, http.MethodPost, "/api/actions/assign_shift", `{"actor":"admin","shift_id":`+itoa(shiftID)+`,"volunteer_id":`+itoa(volID)+`}`)
	assertStatus(t, rr, 200)
	return int(decode(t, rr)["data"].(map[string]any)["id"].(float64))
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestHealthCreateList(t *testing.T) {
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("health=%d", rr.Code)
	}
	body := bytes.NewBufferString(`{"name":"周末路口引导","actor":"tester","payload":{"slots":4}}`)
	req = httptest.NewRequest(http.MethodPost, "/api/shifts", body)
	rr = httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 201 {
		t.Fatalf("create=%d %s", rr.Code, rr.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/shifts?q=路口", nil)
	rr = httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte("周末路口引导")) {
		t.Fatalf("list failed: %d %s", rr.Code, rr.Body.String())
	}
}

func TestUpgradeMigratesLegacyAssignmentForMakeupCheckin(t *testing.T) {
	dbPath := t.TempDir() + "/legacy.db"
	legacyDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.Exec(`CREATE TABLE records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	shiftPayload, _ := json.Marshal(map[string]any{
		"slots": 5, "start_at": now.Add(-time.Hour).Format(time.RFC3339), "end_at": now.Add(time.Hour).Format(time.RFC3339),
	})
	if _, err = legacyDB.Exec(`INSERT INTO records(id,kind,name,status,payload) VALUES(101,'shifts','旧班次','active',?),(102,'volunteers','老志愿者','active','{}'),(103,'assignments','旧分配','active',?)`, string(shiftPayload), `{"shift_id":101,"volunteer_id":102,"note":"升级前分配"}`); err != nil {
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
	rr := doReq(t, a, http.MethodGet, "/api/assignments/103", "")
	assertStatus(t, rr, http.StatusOK)
	data := decode(t, rr)["data"].(map[string]any)
	if data["status"] != statusAssigned || int(data["shift_id"].(float64)) != 101 || int(data["volunteer_id"].(float64)) != 102 {
		t.Fatalf("unexpected migrated assignment: %v", data)
	}
	if err = a.migrate(); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	var count int
	if err = a.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE id=103`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("migrated assignment count=%d err=%v", count, err)
	}
	body := `{"actor":"admin","assignment_id":103,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"升级后补录"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), http.StatusOK)
}

// TestFullLifecycle exercises the normal flow: assign -> checkin -> complete -> grant.
func TestFullLifecycle(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "早班", now.Add(-2*time.Hour), now.Add(2*time.Hour), 5)
	vol := createVolunteer(t, a, "张三")
	as := assignVolunteer(t, a, shift, vol)

	// normal check-in
	rr := doReq(t, a, http.MethodPost, "/api/actions/checkin_shift", `{"actor":"self","assignment_id":`+itoa(as)+`}`)
	assertStatus(t, rr, 200)
	m := decode(t, rr)
	if m["data"].(map[string]any)["checkin_source"] != sourceNormal {
		t.Fatalf("expected normal source, got %v", m["data"])
	}

	// complete
	rr = doReq(t, a, http.MethodPost, "/api/actions/complete_shift", `{"actor":"admin","assignment_id":`+itoa(as)+`}`)
	assertStatus(t, rr, 200)

	// grant points
	rr = doReq(t, a, http.MethodPost, "/api/actions/grant_points", `{"actor":"admin","volunteer_id":`+itoa(vol)+`,"amount":10,"assignment_id":`+itoa(as)+`}`)
	assertStatus(t, rr, 200)

	// assignment detail should reflect completed state
	rr = doReq(t, a, http.MethodGet, "/api/assignments/"+itoa(as), "")
	assertStatus(t, rr, 200)
	d := decode(t, rr)["data"].(map[string]any)
	if d["status"] != statusCompleted {
		t.Fatalf("expected completed, got %v", d["status"])
	}
	if d["checkin_source"] != sourceNormal {
		t.Fatalf("expected normal source, got %v", d["checkin_source"])
	}
}

// TestMakeupCheckinSuccess verifies a makeup check-in marks the assignment as checked
// in (source=makeup) and still allows completion and points to be granted.
func TestMakeupCheckinSuccess(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	// shift already started; now sits inside the allowed makeup window
	shift := createShift(t, a, "路口引导班", now.Add(-2*time.Hour), now.Add(-30*time.Minute), 5)
	vol := createVolunteer(t, a, "李四")
	as := assignVolunteer(t, a, shift, vol)

	body := `{"actor":"admin_a","assignment_id":` + itoa(as) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"设备故障未能签到"}`
	rr := doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body)
	assertStatus(t, rr, 200)
	m := decode(t, rr)["data"].(map[string]any)
	if m["checkin_source"] != sourceMakeup {
		t.Fatalf("expected makeup source, got %v", m["checkin_source"])
	}
	if m["checkin_operator"] != "admin_a" {
		t.Fatalf("expected operator admin_a, got %v", m["checkin_operator"])
	}

	// after makeup the assignment may be completed
	rr = doReq(t, a, http.MethodPost, "/api/actions/complete_shift", `{"actor":"admin","assignment_id":`+itoa(as)+`}`)
	assertStatus(t, rr, 200)

	// and points granted
	rr = doReq(t, a, http.MethodPost, "/api/actions/grant_points", `{"actor":"admin","volunteer_id":`+itoa(vol)+`,"amount":5,"assignment_id":`+itoa(as)+`}`)
	assertStatus(t, rr, 200)

	// assignment is completed with makeup source
	rr = doReq(t, a, http.MethodGet, "/api/assignments/"+itoa(as), "")
	assertStatus(t, rr, 200)
	d := decode(t, rr)["data"].(map[string]any)
	if d["status"] != statusCompleted {
		t.Fatalf("expected completed, got %v", d["status"])
	}
	if d["checkin_source"] != sourceMakeup {
		t.Fatalf("expected makeup source, got %v", d["checkin_source"])
	}
	if d["checkin_reason"] != "设备故障未能签到" {
		t.Fatalf("expected reason preserved, got %v", d["checkin_reason"])
	}
}

// TestMakeupCheckinWindow guards the 30-min-before-start .. 2-hours-after-end rule.
func TestMakeupCheckinWindow(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "窗口班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 5)

	mk := func(assignmentID int, checkinAt time.Time, reason string) *httptest.ResponseRecorder {
		body := `{"actor":"admin","assignment_id":` + itoa(assignmentID) + `,"checkin_at":"` + checkinAt.Format(time.RFC3339) + `","reason":"` + reason + `"}`
		return doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body)
	}

	// within window: start-30m .. end+2h -> now-90m .. now+3h
	inWindow := now.Add(-30 * time.Minute)
	vol := createVolunteer(t, a, "甲")
	as := assignVolunteer(t, a, shift, vol)
	assertStatus(t, mk(as, inWindow, "正常补录"), 200)

	// too early: before start - 30m
	vol2 := createVolunteer(t, a, "乙")
	as2 := assignVolunteer(t, a, shift, vol2)
	assertStatus(t, mk(as2, now.Add(-2*time.Hour), "太早"), 400)

	// too late: after end + 2h
	vol3 := createVolunteer(t, a, "丙")
	as3 := assignVolunteer(t, a, shift, vol3)
	assertStatus(t, mk(as3, now.Add(3*time.Hour+time.Minute), "太晚"), 400)
}

// TestMakeupCheckinReasonValidation checks the non-empty and 200-char rules.
func TestMakeupCheckinReasonValidation(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "原因班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 5)
	vol := createVolunteer(t, a, "王五")
	as := assignVolunteer(t, a, shift, vol)

	mk := func(reason string) *httptest.ResponseRecorder {
		body := `{"actor":"admin","assignment_id":` + itoa(as) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"` + reason + `"}`
		return doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body)
	}

	// empty reason rejected
	assertStatus(t, mk(""), 400)
	// whitespace-only reason rejected
	assertStatus(t, mk("   "), 400)
	// exactly 200 chars accepted
	assertStatus(t, mk(strings.Repeat("a", 200)), 200)
	// 201 chars rejected
	vol2 := createVolunteer(t, a, "赵六")
	as2 := assignVolunteer(t, a, shift, vol2)
	body := `{"actor":"admin","assignment_id":` + itoa(as2) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"` + strings.Repeat("b", 201) + `"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 400)
}

// TestMakeupCheckinStateGuards ensures completed / cancelled / already-checked assignments
// cannot be made up.
func TestMakeupCheckinStateGuards(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "状态班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 10)

	mk := func(assignmentID int) *httptest.ResponseRecorder {
		body := `{"actor":"admin","assignment_id":` + itoa(assignmentID) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"补录"}`
		return doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body)
	}

	// already checked in (normal) -> cannot makeup
	v1 := createVolunteer(t, a, "v1")
	a1 := assignVolunteer(t, a, shift, v1)
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/checkin_shift", `{"actor":"s","assignment_id":`+itoa(a1)+`}`), 200)
	assertStatus(t, mk(a1), 409)

	// completed -> cannot makeup
	v2 := createVolunteer(t, a, "v2")
	a2 := assignVolunteer(t, a, shift, v2)
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/checkin_shift", `{"actor":"s","assignment_id":`+itoa(a2)+`}`), 200)
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/complete_shift", `{"actor":"s","assignment_id":`+itoa(a2)+`}`), 200)
	assertStatus(t, mk(a2), 409)

	// cancelled -> cannot makeup
	v3 := createVolunteer(t, a, "v3")
	a3 := assignVolunteer(t, a, shift, v3)
	assertStatus(t, doReq(t, a, http.MethodDelete, "/api/assignments/"+itoa(a3)+"?actor=admin", ""), 200)
	assertStatus(t, mk(a3), 409)
}

// TestShiftDetailShowsSources confirms GET /api/shifts/{id} embeds assignments with
// their check-in source (normal vs makeup).
func TestShiftDetailShowsSources(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "详情班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 10)

	v1 := createVolunteer(t, a, "正常人")
	a1 := assignVolunteer(t, a, shift, v1)
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/checkin_shift", `{"actor":"s","assignment_id":`+itoa(a1)+`}`), 200)

	v2 := createVolunteer(t, a, "补录人")
	a2 := assignVolunteer(t, a, shift, v2)
	body := `{"actor":"admin","assignment_id":` + itoa(a2) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"迟到补录"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 200)

	rr := doReq(t, a, http.MethodGet, "/api/shifts/"+itoa(shift), "")
	assertStatus(t, rr, 200)
	data := decode(t, rr)["data"].(map[string]any)
	assignments := data["assignments"].([]any)
	if len(assignments) != 2 {
		t.Fatalf("expected 2 assignments in shift detail, got %d", len(assignments))
	}
	sources := map[string]bool{}
	for _, am := range assignments {
		amap := am.(map[string]any)
		sources[amap["checkin_source"].(string)] = true
	}
	if !sources[sourceNormal] || !sources[sourceMakeup] {
		t.Fatalf("expected both normal and makeup sources in shift detail, got %v", sources)
	}
}

// TestCheckinListFilter verifies GET /api/checkins?source= filters by source.
func TestCheckinListFilter(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "列表班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 10)

	v1 := createVolunteer(t, a, "n1")
	a1 := assignVolunteer(t, a, shift, v1)
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/checkin_shift", `{"actor":"s","assignment_id":`+itoa(a1)+`}`), 200)

	v2 := createVolunteer(t, a, "m1")
	a2 := assignVolunteer(t, a, shift, v2)
	body := `{"actor":"admin","assignment_id":` + itoa(a2) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"补录"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 200)

	// all check-ins
	rr := doReq(t, a, http.MethodGet, "/api/checkins", "")
	assertStatus(t, rr, 200)
	items := decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 check-ins, got %d", len(items))
	}

	// filter normal only
	rr = doReq(t, a, http.MethodGet, "/api/checkins?source=normal", "")
	assertStatus(t, rr, 200)
	items = decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["checkin_source"] != sourceNormal {
		t.Fatalf("expected 1 normal check-in, got %v", items)
	}

	// filter makeup only
	rr = doReq(t, a, http.MethodGet, "/api/checkins?source=makeup", "")
	assertStatus(t, rr, 200)
	items = decode(t, rr)["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["checkin_source"] != sourceMakeup {
		t.Fatalf("expected 1 makeup check-in, got %v", items)
	}

	// invalid source
	assertStatus(t, doReq(t, a, http.MethodGet, "/api/checkins?source=bogus", ""), 400)
}

// TestStatsMakeup confirms the stats endpoint reports monthly makeup count and the
// per-operator breakdown.
func TestStatsMakeup(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "统计班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 20)

	mk := func(volName, operator, reason string) {
		v := createVolunteer(t, a, volName)
		as := assignVolunteer(t, a, shift, v)
		body := `{"actor":"` + operator + `","assignment_id":` + itoa(as) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"` + reason + `"}`
		assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 200)
	}
	mk("s1", "admin_a", "原因一")
	mk("s2", "admin_a", "原因二")
	mk("s3", "admin_b", "原因三")
	previousMonth := now.AddDate(0, -1, 0).Format(time.RFC3339)
	if _, err := a.db.Exec(`INSERT INTO assignments(shift_id,volunteer_id,status,checkin_at,checkin_source,checkin_operator) VALUES(?,?,?,?,?,?)`, shift, 9999, statusCheckedIn, previousMonth, sourceMakeup, "old_admin"); err != nil {
		t.Fatal(err)
	}

	rr := doReq(t, a, http.MethodGet, "/api/stats", "")
	assertStatus(t, rr, 200)
	data := decode(t, rr)["data"].(map[string]any)
	makeup := data["makeup"].(map[string]any)
	if int(makeup["month_count"].(float64)) != 3 {
		t.Fatalf("expected month_count=3, got %v", makeup["month_count"])
	}
	ops := makeup["by_operator"].([]any)
	if len(ops) != 2 {
		t.Fatalf("expected 2 operators, got %d", len(ops))
	}
	got := map[string]int{}
	for _, o := range ops {
		om := o.(map[string]any)
		got[om["operator"].(string)] = int(om["count"].(float64))
	}
	if got["admin_a"] != 2 || got["admin_b"] != 1 {
		t.Fatalf("expected admin_a=2 admin_b=1, got %v", got)
	}
	if got["old_admin"] != 0 {
		t.Fatalf("previous-month operator included: %v", got)
	}
}

// TestMakeupAuditLogged ensures every makeup writes an audit log entry.
func TestMakeupAuditLogged(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "审计班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 5)
	vol := createVolunteer(t, a, "审计员")
	as := assignVolunteer(t, a, shift, vol)
	body := `{"actor":"auditor","assignment_id":` + itoa(as) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"留痕"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 200)

	var actor, action string
	var note string
	err := a.db.QueryRow(`SELECT actor,action,note FROM audit_logs WHERE action='makeup_checkin' AND target_id=? ORDER BY id DESC LIMIT 1`, as).Scan(&actor, &action, &note)
	if err != nil {
		t.Fatalf("audit log not found: %v", err)
	}
	if actor != "auditor" || action != "makeup_checkin" || note != "留痕" {
		t.Fatalf("unexpected audit row: actor=%s action=%s note=%s", actor, action, note)
	}
}

// TestAssignValidation covers slot capacity, duplicate and archived-volunteer rules.
func TestAssignValidation(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	shift := createShift(t, a, "满员班", now.Add(-1*time.Hour), now.Add(1*time.Hour), 1)
	v1 := createVolunteer(t, a, "唯一人")
	v2 := createVolunteer(t, a, "第二人")
	assignVolunteer(t, a, shift, v1)

	// slot full
	rr := doReq(t, a, http.MethodPost, "/api/actions/assign_shift", `{"actor":"admin","shift_id":`+itoa(shift)+`,"volunteer_id":`+itoa(v2)+`}`)
	assertStatus(t, rr, 409)

	// duplicate assignment
	rr = doReq(t, a, http.MethodPost, "/api/actions/assign_shift", `{"actor":"admin","shift_id":`+itoa(shift)+`,"volunteer_id":`+itoa(v1)+`}`)
	assertStatus(t, rr, 409)

	// archived volunteer cannot be assigned
	rr = doReq(t, a, http.MethodDelete, "/api/volunteers/"+itoa(v2)+"?actor=admin", "")
	assertStatus(t, rr, 200)
	shift2 := createShift(t, a, "第二班", now.Add(3*time.Hour), now.Add(5*time.Hour), 5)
	rr = doReq(t, a, http.MethodPost, "/api/actions/assign_shift", `{"actor":"admin","shift_id":`+itoa(shift2)+`,"volunteer_id":`+itoa(v2)+`}`)
	assertStatus(t, rr, 404)
}

// TestAssignOverlap ensures a volunteer cannot be double-booked on overlapping shifts.
func TestAssignOverlap(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	s1 := createShift(t, a, "重叠班A", now.Add(-30*time.Minute), now.Add(90*time.Minute), 5)
	s2 := createShift(t, a, "重叠班B", now.Add(0), now.Add(2*time.Hour), 5)
	vol := createVolunteer(t, a, "分身人")
	assignVolunteer(t, a, s1, vol)

	rr := doReq(t, a, http.MethodPost, "/api/actions/assign_shift", `{"actor":"admin","shift_id":`+itoa(s2)+`,"volunteer_id":`+itoa(vol)+`}`)
	assertStatus(t, rr, 409)
}

// TestMakeupMissingShiftTimes ensures a shift without start/end cannot host a makeup.
func TestMakeupMissingShiftTimes(t *testing.T) {
	a := newTestApp(t)
	// shift without start_at/end_at (only slots), like the legacy create flow
	rr := doReq(t, a, http.MethodPost, "/api/shifts", `{"name":"无时间班","actor":"admin","payload":{"slots":4}}`)
	assertStatus(t, rr, 201)
	shift := int(decode(t, rr)["data"].(map[string]any)["id"].(float64))
	vol := createVolunteer(t, a, "无名")
	as := assignVolunteer(t, a, shift, vol)
	now := time.Now()
	body := `{"actor":"admin","assignment_id":` + itoa(as) + `,"checkin_at":"` + now.Format(time.RFC3339) + `","reason":"无时间"}`
	assertStatus(t, doReq(t, a, http.MethodPost, "/api/actions/makeup_checkin", body), 400)
}
