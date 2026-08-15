package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newTestApp(t *testing.T) *app {
	t.Helper()
	t.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	return a
}

func requestJSON(t *testing.T, a *app, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var buf *bytes.Buffer
	if body == "" {
		buf = bytes.NewBuffer(nil)
	} else {
		buf = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, path, buf)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func createRecord(t *testing.T, a *app, kind, name, status, payload string) int {
	t.Helper()
	if status == "" {
		status = "active"
	}
	body := fmt.Sprintf(`{"name":%q,"status":%q,"actor":"tester","payload":%s}`, name, status, payload)
	rr := requestJSON(t, a, http.MethodPost, "/api/"+kind, body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create %s: status=%d body=%s", kind, rr.Code, rr.Body.String())
	}
	var out struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Data.ID
}

func seededSkillID(t *testing.T, a *app) int {
	t.Helper()
	var id int
	if err := a.db.QueryRow(`SELECT id FROM records WHERE kind='skills' AND name='秩序引导' AND deleted_at IS NULL`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCertificationValidationAndUniqueness(t *testing.T) {
	a := newTestApp(t)
	volunteerID := createRecord(t, a, "volunteers", "张三", "active", `{}`)
	skillID := seededSkillID(t, a)

	future := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	rr := requestJSON(t, a, http.MethodPost, "/api/certifications", fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"专家","certified_at":%q}`, volunteerID, skillID, future))
	if rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("level must")) || !bytes.Contains(rr.Body.Bytes(), []byte("later than today")) {
		t.Fatalf("expected level and future-date errors: %d %s", rr.Code, rr.Body.String())
	}

	certifiedAt := time.Now().AddDate(0, -1, 0).Format("2006-01-02")
	expiresAt := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	body := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"中级","certified_at":%q,"expires_at":%q,"note":"现场考核","actor":"admin"}`, volunteerID, skillID, certifiedAt, expiresAt)
	rr = requestJSON(t, a, http.MethodPost, "/api/certifications", body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create certification: %d %s", rr.Code, rr.Body.String())
	}
	rr = requestJSON(t, a, http.MethodPost, "/api/certifications", body)
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate active certification should conflict: %d %s", rr.Code, rr.Body.String())
	}

	var audits int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE kind='certifications' AND action='create' AND actor='admin'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("certification audit count=%d err=%v", audits, err)
	}
}

func TestHistoricalCertificationAllowedAlongsideCurrentCertification(t *testing.T) {
	a := newTestApp(t)
	volunteerID := createRecord(t, a, "volunteers", "历史认证志愿者", "active", `{}`)
	skillID := seededSkillID(t, a)
	currentStart := time.Now().AddDate(0, -1, 0).Format("2006-01-02")
	currentEnd := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	current := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"高级","certified_at":%q,"expires_at":%q}`, volunteerID, skillID, currentStart, currentEnd)
	if rr := requestJSON(t, a, http.MethodPost, "/api/certifications", current); rr.Code != http.StatusCreated {
		t.Fatalf("create current certification: %d %s", rr.Code, rr.Body.String())
	}

	historyStart := time.Now().AddDate(-2, 0, 0).Format("2006-01-02")
	historyEnd := time.Now().AddDate(-1, 0, 0).Format("2006-01-02")
	history := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"初级","certified_at":%q,"expires_at":%q}`, volunteerID, skillID, historyStart, historyEnd)
	if rr := requestJSON(t, a, http.MethodPost, "/api/certifications", history); rr.Code != http.StatusCreated {
		t.Fatalf("backfill historical certification: %d %s", rr.Code, rr.Body.String())
	}

	var count int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM certifications WHERE volunteer_id=? AND skill_id=? AND deleted_at IS NULL`, volunteerID, skillID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("certification count=%d err=%v", count, err)
	}
}

func TestCertificationFilterSummaryAndStats(t *testing.T) {
	a := newTestApp(t)
	volunteerID := createRecord(t, a, "volunteers", "李四", "active", `{}`)
	skillID := seededSkillID(t, a)
	certifiedAt := time.Now().AddDate(0, -1, 0).Format("2006-01-02")
	expiresAt := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	body := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"高级","certified_at":%q,"expires_at":%q}`, volunteerID, skillID, certifiedAt, expiresAt)
	if rr := requestJSON(t, a, http.MethodPost, "/api/certifications", body); rr.Code != http.StatusCreated {
		t.Fatalf("create certification: %d %s", rr.Code, rr.Body.String())
	}

	path := fmt.Sprintf("/api/certifications?volunteer_id=%d&skill_id=%d&level=高级&valid=true", volunteerID, skillID)
	rr := requestJSON(t, a, http.MethodGet, path, "")
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(`"level":"高级"`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"valid":true`)) {
		t.Fatalf("filtered list: %d %s", rr.Code, rr.Body.String())
	}
	rr = requestJSON(t, a, http.MethodGet, fmt.Sprintf("/api/volunteers/%d", volunteerID), "")
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(`"certifications"`)) || !bytes.Contains(rr.Body.Bytes(), []byte("秩序引导")) {
		t.Fatalf("volunteer summary: %d %s", rr.Code, rr.Body.String())
	}
	rr = requestJSON(t, a, http.MethodGet, "/api/stats", "")
	if rr.Code != http.StatusOK || !bytes.Contains(rr.Body.Bytes(), []byte(`"skill_availability"`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"available_volunteers":1`)) {
		t.Fatalf("skill stats: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAssignmentRequiresSufficientCurrentCertification(t *testing.T) {
	a := newTestApp(t)
	volunteerID := createRecord(t, a, "volunteers", "王五", "active", `{}`)
	skillID := seededSkillID(t, a)
	shiftID := createRecord(t, a, "shifts", "应急服务", "active", fmt.Sprintf(`{"required_skill_id":%d,"min_skill_level":"高级"}`, skillID))
	assign := fmt.Sprintf(`{"actor":"admin","target_id":%d,"volunteer_id":%d}`, shiftID, volunteerID)

	rr := requestJSON(t, a, http.MethodPost, "/api/actions/assign_shift", assign)
	if rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("no valid certification")) {
		t.Fatalf("uncertified assignment: %d %s", rr.Code, rr.Body.String())
	}
	certifiedAt := time.Now().AddDate(0, -1, 0).Format("2006-01-02")
	expiresAt := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	cert := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"中级","certified_at":%q,"expires_at":%q}`, volunteerID, skillID, certifiedAt, expiresAt)
	rr = requestJSON(t, a, http.MethodPost, "/api/certifications", cert)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create certification: %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	rr = requestJSON(t, a, http.MethodPost, "/api/actions/assign_shift", assign)
	if rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("level insufficient")) {
		t.Fatalf("low-level assignment: %d %s", rr.Code, rr.Body.String())
	}
	rr = requestJSON(t, a, http.MethodPatch, fmt.Sprintf("/api/certifications/%d", created.Data.ID), `{"level":"高级","actor":"admin"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("upgrade certification: %d %s", rr.Code, rr.Body.String())
	}
	rr = requestJSON(t, a, http.MethodPost, "/api/actions/assign_shift", assign)
	if rr.Code != http.StatusOK {
		t.Fatalf("qualified assignment: %d %s", rr.Code, rr.Body.String())
	}
}

func TestDirectAssignmentCreationEnforcesVolunteerAndCertification(t *testing.T) {
	a := newTestApp(t)
	skillID := seededSkillID(t, a)
	shiftID := createRecord(t, a, "shifts", "高级技能班次", "active", fmt.Sprintf(`{"required_skill_id":%d,"min_skill_level":"高级"}`, skillID))
	directAssignment := func(volunteerID int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"name":"直接分配","actor":"admin","payload":{"shift_id":%d,"volunteer_id":%d}}`, shiftID, volunteerID)
		return requestJSON(t, a, http.MethodPost, "/api/assignments", body)
	}

	inactiveID := createRecord(t, a, "volunteers", "停用志愿者", "inactive", `{}`)
	if rr := directAssignment(inactiveID); rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("not active")) {
		t.Fatalf("inactive direct assignment: %d %s", rr.Code, rr.Body.String())
	}

	volunteerID := createRecord(t, a, "volunteers", "技能不足志愿者", "active", `{}`)
	start := time.Now().AddDate(-1, 0, 0).Format("2006-01-02")
	future := time.Now().AddDate(1, 0, 0).Format("2006-01-02")
	lowCert := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"中级","certified_at":%q,"expires_at":%q}`, volunteerID, skillID, start, future)
	if rr := requestJSON(t, a, http.MethodPost, "/api/certifications", lowCert); rr.Code != http.StatusCreated {
		t.Fatalf("create low certification: %d %s", rr.Code, rr.Body.String())
	}
	if rr := directAssignment(volunteerID); rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("level insufficient")) {
		t.Fatalf("low-level direct assignment: %d %s", rr.Code, rr.Body.String())
	}

	expiredVolunteerID := createRecord(t, a, "volunteers", "认证过期志愿者", "active", `{}`)
	expiredStart := time.Now().AddDate(-2, 0, 0).Format("2006-01-02")
	expiredEnd := time.Now().AddDate(-1, 0, 0).Format("2006-01-02")
	expiredCert := fmt.Sprintf(`{"volunteer_id":%d,"skill_id":%d,"level":"高级","certified_at":%q,"expires_at":%q}`, expiredVolunteerID, skillID, expiredStart, expiredEnd)
	if rr := requestJSON(t, a, http.MethodPost, "/api/certifications", expiredCert); rr.Code != http.StatusCreated {
		t.Fatalf("create expired certification: %d %s", rr.Code, rr.Body.String())
	}
	if rr := directAssignment(expiredVolunteerID); rr.Code != http.StatusBadRequest || !bytes.Contains(rr.Body.Bytes(), []byte("no valid certification")) {
		t.Fatalf("expired direct assignment: %d %s", rr.Code, rr.Body.String())
	}

	var assignments int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='assignments'`).Scan(&assignments); err != nil || assignments != 0 {
		t.Fatalf("rejected assignments persisted=%d err=%v", assignments, err)
	}
	var lowCertID int
	if err := a.db.QueryRow(`SELECT id FROM certifications WHERE volunteer_id=? AND skill_id=?`, volunteerID, skillID).Scan(&lowCertID); err != nil {
		t.Fatal(err)
	}
	if rr := requestJSON(t, a, http.MethodPatch, fmt.Sprintf("/api/certifications/%d", lowCertID), `{"level":"高级"}`); rr.Code != http.StatusOK {
		t.Fatalf("upgrade certification: %d %s", rr.Code, rr.Body.String())
	}
	if rr := directAssignment(volunteerID); rr.Code != http.StatusCreated {
		t.Fatalf("qualified direct assignment: %d %s", rr.Code, rr.Body.String())
	}
}
