package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// levelRank maps a certification level to an ordered rank so that
// "level sufficient" checks can be expressed as a numeric comparison.
// Only 初级/中级/高级 are allowed.
var levelRank = map[string]int{"初级": 1, "中级": 2, "高级": 3}

// certSchema is the dedicated SQLite schema for skill certifications.
// Unlike the generic records table, certifications carry structured
// columns so the "at most one valid cert per volunteer+skill" rule and
// expiry checks can run efficiently and be validated in transactions.
const certSchema = `CREATE TABLE IF NOT EXISTS certifications(id INTEGER PRIMARY KEY AUTOINCREMENT,volunteer_id INTEGER NOT NULL,skill_id INTEGER NOT NULL,level TEXT NOT NULL,certified_at TEXT NOT NULL,expires_at TEXT,note TEXT NOT NULL DEFAULT '',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,FOREIGN KEY(volunteer_id) REFERENCES records(id),FOREIGN KEY(skill_id) REFERENCES records(id))`

const certIndex = `CREATE INDEX IF NOT EXISTS idx_cert_vol_skill ON certifications(volunteer_id,skill_id)`

// today returns the current local date as YYYY-MM-DD, the format used
// for certified_at / expires_at throughout the certification feature.
func today() string { return time.Now().Format("2006-01-02") }

// validDate parses and normalises a YYYY-MM-DD date string.
func validDate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return "", false
	}
	return t.Format("2006-01-02"), true
}

// certValidAt reports whether a non-deleted certification is currently
// valid: a certification with no expiry never expires; otherwise it is
// valid through the end of its expires_at day.
func certValidAt(expiresAt sql.NullString) bool {
	return !expiresAt.Valid || expiresAt.String >= today()
}

func nullStr(ns sql.NullString) any {
	if ns.Valid {
		return ns.String
	}
	return nil
}

type certInput struct {
	volunteerID int64
	skillID     int64
	level       string
	certifiedAt string
	expiresAt   string
	hasExpires  bool
	note        string
	actor       string
}

// parseCertBody decodes and validates the JSON body for create. It only
// enforces field-level rules; reference existence and uniqueness are
// checked inside the transaction in the handler.
func parseCertBody(r *http.Request) (certInput, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return certInput{}, []string{"invalid json"}
	}
	c := certInput{
		volunteerID: int64(num(in["volunteer_id"])),
		skillID:     int64(num(in["skill_id"])),
		level:       strings.TrimSpace(value(in["level"], "")),
		certifiedAt: strings.TrimSpace(value(in["certified_at"], "")),
		note:        value(in["note"], ""),
		actor:       value(in["actor"], "system"),
	}
	if v, ok := in["expires_at"].(string); ok && strings.TrimSpace(v) != "" {
		c.expiresAt = strings.TrimSpace(v)
		c.hasExpires = true
	}
	errs := []string{}
	if c.volunteerID <= 0 {
		errs = append(errs, "volunteer_id is required")
	}
	if c.skillID <= 0 {
		errs = append(errs, "skill_id is required")
	}
	if levelRank[c.level] == 0 {
		errs = append(errs, "level must be one of 初级/中级/高级")
	}
	if cd, ok := validDate(c.certifiedAt); !ok {
		errs = append(errs, "certified_at must be a valid date (YYYY-MM-DD)")
	} else {
		c.certifiedAt = cd
		if cd > today() {
			errs = append(errs, "certified_at must not be later than today")
		}
	}
	if c.hasExpires {
		if ed, ok := validDate(c.expiresAt); !ok {
			errs = append(errs, "expires_at must be a valid date (YYYY-MM-DD)")
		} else {
			c.expiresAt = ed
			if c.certifiedAt != "" && ed <= c.certifiedAt {
				errs = append(errs, "expires_at must be after certified_at")
			}
		}
	}
	return c, errs
}

// refExists checks that a non-deleted record of the given kind exists.
func refExists(tx *sql.Tx, kind string, id int64) bool {
	var s string
	err := tx.QueryRow(`SELECT status FROM records WHERE kind=? AND id=? AND deleted_at IS NULL`, kind, id).Scan(&s)
	return err == nil
}

// activeCertExists reports whether a currently-valid (non-deleted,
// non-expired) certification exists for the volunteer+skill pair,
// optionally excluding excludeID (used when updating).
func activeCertExists(tx *sql.Tx, volunteerID, skillID, excludeID int64) (bool, error) {
	q := `SELECT 1 FROM certifications WHERE volunteer_id=? AND skill_id=? AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at >= ?)`
	args := []any{volunteerID, skillID, today()}
	if excludeID > 0 {
		q += " AND id<>?"
		args = append(args, excludeID)
	}
	var one int
	err := tx.QueryRow(q, args...).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func certIsCurrentlyValid(hasExpires bool, expiresAt string) bool {
	return !hasExpires || expiresAt >= today()
}

// txAudit writes an audit log entry within a transaction so the audit
// record commits or rolls back together with the data change.
func txAudit(tx *sql.Tx, actor, action, kind string, id int64, note string) error {
	_, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
	return err
}

// certRoutes dispatches /api/certifications requests. Certifications use
// a dedicated schema and therefore bypass the generic records handlers.
func (a *app) certRoutes(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			a.listCerts(w, r)
		case http.MethodPost:
			a.createCert(w, r)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detailCert(w, id)
		case http.MethodPatch:
			a.updateCert(w, r, id)
		case http.MethodDelete:
			a.deleteCert(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) listCerts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "deleted_at IS NULL", []any{}
	if s := q.Get("volunteer_id"); s != "" {
		if vid, err := strconv.ParseInt(s, 10, 64); err == nil && vid > 0 {
			where += " AND volunteer_id=?"
			args = append(args, vid)
		}
	}
	if s := q.Get("skill_id"); s != "" {
		if sid, err := strconv.ParseInt(s, 10, 64); err == nil && sid > 0 {
			where += " AND skill_id=?"
			args = append(args, sid)
		}
	}
	if s := q.Get("level"); s != "" && levelRank[s] > 0 {
		where += " AND level=?"
		args = append(args, s)
	}
	switch q.Get("valid") {
	case "true":
		where += " AND (expires_at IS NULL OR expires_at >= ?)"
		args = append(args, today())
	case "false":
		where += " AND expires_at IS NOT NULL AND expires_at < ?"
		args = append(args, today())
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,volunteer_id,skill_id,level,certified_at,expires_at,note,created_at,updated_at FROM certifications WHERE %s ORDER BY id DESC LIMIT ? OFFSET ?`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var vid, sid int64
		var level, certifiedAt, note, c, u string
		var expiresAt sql.NullString
		_ = rows.Scan(&id, &vid, &sid, &level, &certifiedAt, &expiresAt, &note, &c, &u)
		out = append(out, map[string]any{
			"id": id, "volunteer_id": vid, "skill_id": sid, "level": level,
			"certified_at": certifiedAt, "expires_at": nullStr(expiresAt), "note": note,
			"valid": certValidAt(expiresAt), "created_at": c, "updated_at": u,
		})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) createCert(w http.ResponseWriter, r *http.Request) {
	in, errs := parseCertBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	if !refExists(tx, "volunteers", in.volunteerID) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"volunteer not found"}})
		return
	}
	if !refExists(tx, "skills", in.skillID) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"skill not found"}})
		return
	}
	if certIsCurrentlyValid(in.hasExpires, in.expiresAt) {
		if dup, err := activeCertExists(tx, in.volunteerID, in.skillID, 0); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		} else if dup {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an active certification already exists for this volunteer and skill"}})
			return
		}
	}
	var expires any
	if in.hasExpires {
		expires = in.expiresAt
	}
	res, err := tx.Exec(`INSERT INTO certifications(volunteer_id,skill_id,level,certified_at,expires_at,note) VALUES(?,?,?,?,?,?)`, in.volunteerID, in.skillID, in.level, in.certifiedAt, expires, in.note)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	if err := txAudit(tx, in.actor, "create", "certifications", id, in.note); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detailCert(w http.ResponseWriter, id int) {
	var cid int
	var vid, sid int64
	var level, certifiedAt, note, c, u string
	var expiresAt sql.NullString
	err := a.db.QueryRow(`SELECT id,volunteer_id,skill_id,level,certified_at,expires_at,note,created_at,updated_at FROM certifications WHERE id=? AND deleted_at IS NULL`, id).Scan(&cid, &vid, &sid, &level, &certifiedAt, &expiresAt, &note, &c, &u)
	if err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"id": cid, "volunteer_id": vid, "skill_id": sid, "level": level,
		"certified_at": certifiedAt, "expires_at": nullStr(expiresAt), "note": note,
		"valid": certValidAt(expiresAt), "created_at": c, "updated_at": u,
	}})
}

func (a *app) updateCert(w http.ResponseWriter, r *http.Request, id int) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	var vid, sid int64
	var level, certifiedAt, note string
	var expiresAt sql.NullString
	err = tx.QueryRow(`SELECT volunteer_id,skill_id,level,certified_at,expires_at,note FROM certifications WHERE id=? AND deleted_at IS NULL`, id).Scan(&vid, &sid, &level, &certifiedAt, &expiresAt, &note)
	if err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	// Apply provided overrides, keeping existing values for omitted fields.
	if v, ok := in["volunteer_id"]; ok {
		if n := int64(num(v)); n > 0 {
			vid = n
		}
	}
	if v, ok := in["skill_id"]; ok {
		if n := int64(num(v)); n > 0 {
			sid = n
		}
	}
	if v, ok := in["level"]; ok {
		if s := strings.TrimSpace(value(v, "")); s != "" {
			level = s
		}
	}
	if v, ok := in["certified_at"]; ok {
		certifiedAt = strings.TrimSpace(value(v, ""))
	}
	if v, ok := in["note"]; ok {
		note = value(v, "")
	}
	hasExpires := expiresAt.Valid
	expiresStr := ""
	if expiresAt.Valid {
		expiresStr = expiresAt.String
	}
	if v, ok := in["expires_at"]; ok {
		if s, ok2 := v.(string); ok2 && strings.TrimSpace(s) != "" {
			expiresStr = strings.TrimSpace(s)
			hasExpires = true
		} else {
			hasExpires = false
			expiresStr = ""
		}
	}
	// Validate the merged state.
	errs := []string{}
	if vid <= 0 {
		errs = append(errs, "volunteer_id is required")
	}
	if sid <= 0 {
		errs = append(errs, "skill_id is required")
	}
	if levelRank[level] == 0 {
		errs = append(errs, "level must be one of 初级/中级/高级")
	}
	if cd, ok := validDate(certifiedAt); !ok {
		errs = append(errs, "certified_at must be a valid date (YYYY-MM-DD)")
	} else {
		certifiedAt = cd
		if cd > today() {
			errs = append(errs, "certified_at must not be later than today")
		}
	}
	var expiresVal any
	if hasExpires {
		if ed, ok := validDate(expiresStr); !ok {
			errs = append(errs, "expires_at must be a valid date (YYYY-MM-DD)")
		} else {
			expiresStr = ed
			if certifiedAt != "" && ed <= certifiedAt {
				errs = append(errs, "expires_at must be after certified_at")
			}
			expiresVal = ed
		}
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !refExists(tx, "volunteers", vid) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"volunteer not found"}})
		return
	}
	if !refExists(tx, "skills", sid) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"skill not found"}})
		return
	}
	if certIsCurrentlyValid(hasExpires, expiresStr) {
		if dup, err := activeCertExists(tx, vid, sid, int64(id)); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		} else if dup {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"an active certification already exists for this volunteer and skill"}})
			return
		}
	}
	if _, err := tx.Exec(`UPDATE certifications SET volunteer_id=?,skill_id=?,level=?,certified_at=?,expires_at=?,note=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, vid, sid, level, certifiedAt, expiresVal, note, id); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := txAudit(tx, value(in["actor"], "system"), "update", "certifications", int64(id), note); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) deleteCert(w http.ResponseWriter, r *http.Request, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE certifications SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if err := txAudit(tx, actor, "delete", "certifications", int64(id), ""); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "deleted"})
}

// volunteerCertSummary builds the certification summary attached to a
// volunteer detail response.
func (a *app) volunteerCertSummary(volunteerID int) map[string]any {
	rows, err := a.db.Query(`SELECT c.id,c.skill_id,s.name,c.level,c.certified_at,c.expires_at FROM certifications c JOIN records s ON s.id=c.skill_id WHERE c.volunteer_id=? AND c.deleted_at IS NULL ORDER BY c.id`, volunteerID)
	if err != nil {
		return map[string]any{"total": 0, "items": []map[string]any{}}
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var cid int
		var sid int64
		var sname, level, certifiedAt string
		var expiresAt sql.NullString
		_ = rows.Scan(&cid, &sid, &sname, &level, &certifiedAt, &expiresAt)
		items = append(items, map[string]any{
			"id": cid, "skill_id": sid, "skill_name": sname, "level": level,
			"certified_at": certifiedAt, "expires_at": nullStr(expiresAt),
			"valid": certValidAt(expiresAt),
		})
	}
	return map[string]any{"total": len(items), "items": items}
}

// validateShiftPayload validates the skill-related fields of a shift
// payload: required_skill_id must reference an existing skill, and
// min_skill_level (if set) must be a valid level and requires
// required_skill_id. Returns validation error strings.
func (a *app) validateShiftPayload(payload any) []string {
	errs := []string{}
	m, ok := payload.(map[string]any)
	if !ok {
		return errs
	}
	sid := int64(num(m["required_skill_id"]))
	minLevel := strings.TrimSpace(value(m["min_skill_level"], ""))
	if minLevel != "" {
		if levelRank[minLevel] == 0 {
			errs = append(errs, "min_skill_level must be one of 初级/中级/高级")
		}
		if sid == 0 {
			errs = append(errs, "required_skill_id is required when min_skill_level is set")
		}
	}
	if sid != 0 {
		var s string
		if err := a.db.QueryRow(`SELECT status FROM records WHERE kind='skills' AND id=? AND deleted_at IS NULL`, sid).Scan(&s); err != nil {
			errs = append(errs, "required_skill_id does not reference an existing skill")
		}
	}
	return errs
}

// assignShift validates and records a shift assignment. The volunteer
// must be active, and if the shift requires a skill the volunteer must
// hold a valid (non-expired) certification at a sufficient level.
func (a *app) assignShift(w http.ResponseWriter, in map[string]any) {
	actor := value(in["actor"], "")
	shiftID := int64(num(in["target_id"]))
	volunteerID := int64(num(in["volunteer_id"]))
	if actor == "" || shiftID == 0 || volunteerID == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor, target_id (shift) and volunteer_id are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	if status, message, validationErr := validateAssignment(tx, shiftID, volunteerID); validationErr != "" {
		write(w, status, resp{Code: status, Message: message, Errors: []string{validationErr}})
		return
	}
	note := value(in["note"], "")
	if err := txAudit(tx, actor, "assign_shift", "assignments", shiftID, fmt.Sprintf("volunteer_id=%d; %s", volunteerID, note)); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "done"})
}

func validateAssignment(tx *sql.Tx, shiftID, volunteerID int64) (int, string, string) {
	var shiftPayload string
	if err := tx.QueryRow(`SELECT payload FROM records WHERE kind='shifts' AND id=? AND deleted_at IS NULL`, shiftID).Scan(&shiftPayload); err != nil {
		return http.StatusNotFound, "not_found", "shift not found"
	}
	var volunteerStatus string
	if err := tx.QueryRow(`SELECT status FROM records WHERE kind='volunteers' AND id=? AND deleted_at IS NULL`, volunteerID).Scan(&volunteerStatus); err != nil {
		return http.StatusNotFound, "not_found", "volunteer not found"
	}
	if volunteerStatus != "active" {
		return http.StatusBadRequest, "validation_failed", "volunteer is not active"
	}
	payload, _ := raw(shiftPayload).(map[string]any)
	requiredSkill := int64(num(payload["required_skill_id"]))
	if requiredSkill == 0 {
		return 0, "", ""
	}
	minLevel := value(payload["min_skill_level"], "初级")
	if levelRank[minLevel] == 0 {
		minLevel = "初级"
	}
	var certLevel string
	err := tx.QueryRow(`SELECT level FROM certifications WHERE volunteer_id=? AND skill_id=? AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at >= ?) ORDER BY CASE level WHEN '高级' THEN 3 WHEN '中级' THEN 2 WHEN '初级' THEN 1 ELSE 0 END DESC LIMIT 1`, volunteerID, requiredSkill, today()).Scan(&certLevel)
	if err == sql.ErrNoRows {
		return http.StatusBadRequest, "validation_failed", "volunteer has no valid certification for the required skill"
	}
	if err != nil {
		return http.StatusInternalServerError, "db_error", "failed to validate certification"
	}
	if levelRank[certLevel] < levelRank[minLevel] {
		return http.StatusBadRequest, "validation_failed", "certification level insufficient"
	}
	return 0, "", ""
}
