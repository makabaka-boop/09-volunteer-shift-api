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
