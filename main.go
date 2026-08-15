package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "volunteer shift api"
	port        = "8114"
	defaultDB   = "/data/shifts.db"

	// assignment lifecycle statuses
	statusAssigned  = "assigned"
	statusCheckedIn = "checked_in"
	statusCompleted = "completed"
	statusCancelled = "cancelled"

	// check-in sources
	sourceNormal = "normal"
	sourceMakeup = "makeup"

	// makeup time window boundaries
	makeupBeforeShift = 30 * time.Minute
	makeupAfterShift  = 2 * time.Hour
	maxReasonRunes    = 200
)

var resources = map[string]bool{"volunteers": true, "skills": true, "shifts": true, "assignments": true, "points": true}
var actions = map[string]bool{"assign_shift": true, "checkin_shift": true, "makeup_checkin": true, "complete_shift": true, "grant_points": true}
var seedKind = "skills"
var seeds = []string{"秩序引导", "信息登记", "物资整理"}

type app struct{ db *sql.DB }

type resp struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    any      `json:"data,omitempty"`
	Errors  []string `json:"errors,omitempty"`
}

// assignment is the structured record of a volunteer being placed on a shift and
// progressing through the assigned -> checked_in -> completed lifecycle (or cancelled).
type assignment struct {
	ID              int    `json:"id"`
	ShiftID         int    `json:"shift_id"`
	ShiftName       string `json:"shift_name,omitempty"`
	VolunteerID     int    `json:"volunteer_id"`
	VolunteerName   string `json:"volunteer_name,omitempty"`
	Status          string `json:"status"`
	CheckinAt       string `json:"checkin_at,omitempty"`
	CheckinSource   string `json:"checkin_source,omitempty"`
	CheckinReason   string `json:"checkin_reason,omitempty"`
	CheckinOperator string `json:"checkin_operator,omitempty"`
	CompleteAt      string `json:"complete_at,omitempty"`
	Note            string `json:"note,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

func main() {
	a, err := newApp()
	if err != nil {
		log.Fatal(err)
	}
	defer a.db.Close()
	log.Printf("service=%q port=%s", serviceName, port)
	log.Fatal(http.ListenAndServe(":"+port, a))
}

func newApp() (*app, error) {
	p := getenv("DB_PATH", defaultDB)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	a := &app{db: db}
	return a, a.migrate()
}

func (a *app) migrate() error {
	stmts := []string{
		// generic record store: volunteers, skills, shifts, points (kept for API compatibility)
		`CREATE TABLE IF NOT EXISTS records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS audit_logs(id INTEGER PRIMARY KEY AUTOINCREMENT,actor TEXT NOT NULL,action TEXT NOT NULL,kind TEXT,target_id INTEGER,note TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		// structured assignment lifecycle (source of truth for check-in / completion / makeup)
		`CREATE TABLE IF NOT EXISTS assignments(id INTEGER PRIMARY KEY AUTOINCREMENT,shift_id INTEGER NOT NULL,volunteer_id INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'assigned',checkin_at TEXT,checkin_source TEXT,checkin_reason TEXT,checkin_operator TEXT,complete_at TEXT,note TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE INDEX IF NOT EXISTS idx_assignments_shift ON assignments(shift_id)`,
		`CREATE INDEX IF NOT EXISTS idx_assignments_volunteer ON assignments(volunteer_id)`,
		`CREATE INDEX IF NOT EXISTS idx_assignments_status ON assignments(status)`,
		`CREATE INDEX IF NOT EXISTS idx_assignments_source ON assignments(checkin_source)`,
	}
	for _, s := range stmts {
		if _, err := a.db.Exec(s); err != nil {
			return err
		}
	}
	if err := a.migrateLegacyAssignments(); err != nil {
		return err
	}
	for _, n := range seeds {
		_, _ = a.db.Exec(`INSERT INTO records(kind,name,status,payload) SELECT ?,?,'active','{}' WHERE NOT EXISTS(SELECT 1 FROM records WHERE kind=? AND name=? AND deleted_at IS NULL)`, seedKind, n, seedKind, n)
	}
	return nil
}

func (a *app) migrateLegacyAssignments() error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id,status,payload,deleted_at,created_at,updated_at FROM records WHERE kind='assignments'`)
	if err != nil {
		return err
	}
	type legacyAssignment struct {
		id                   int
		status, payload      string
		deletedAt            sql.NullString
		createdAt, updatedAt string
	}
	legacy := []legacyAssignment{}
	for rows.Next() {
		var old legacyAssignment
		if err := rows.Scan(&old.id, &old.status, &old.payload, &old.deletedAt, &old.createdAt, &old.updatedAt); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, old)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, old := range legacy {
		var payload map[string]any
		if json.Unmarshal([]byte(old.payload), &payload) != nil {
			continue
		}
		shiftID := intID(payload["shift_id"])
		if shiftID == 0 {
			shiftID = intID(payload["target_id"])
		}
		volunteerID := intID(payload["volunteer_id"])
		if shiftID == 0 || volunteerID == 0 {
			continue
		}
		checkinAt := valueAny(payload["checkin_at"], "")
		checkinSource := valueAny(payload["checkin_source"], "")
		if checkinAt != "" && checkinSource != sourceNormal && checkinSource != sourceMakeup {
			checkinSource = sourceNormal
		}
		completeAt := valueAny(payload["complete_at"], "")
		status := statusAssigned
		switch {
		case old.deletedAt.Valid || old.status == statusCancelled:
			status = statusCancelled
		case completeAt != "" || old.status == statusCompleted:
			status = statusCompleted
		case checkinAt != "" || old.status == statusCheckedIn:
			status = statusCheckedIn
		}
		_, err = tx.Exec(`INSERT INTO assignments(id,shift_id,volunteer_id,status,checkin_at,checkin_source,checkin_reason,checkin_operator,complete_at,note,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			old.id, shiftID, volunteerID, status, nullableString(checkinAt), nullableString(checkinSource), nullableString(valueAny(payload["checkin_reason"], "")), nullableString(valueAny(payload["checkin_operator"], "")), nullableString(completeAt), nullableString(valueAny(payload["note"], "")), old.createdAt, old.updatedAt)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf(`method=%s path=%s remote=%s`, r.Method, r.URL.Path, r.RemoteAddr)
	switch {
	case r.URL.Path == "/health":
		write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]string{"service": serviceName}})
	case strings.HasPrefix(r.URL.Path, "/api/stats"):
		a.stats(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/checkins"):
		a.checkins(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/actions/"):
		a.doAction(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		a.records(w, r)
	default:
		write(w, 404, resp{Code: 404, Message: "not_found"})
	}
}

// records dispatches the generic CRUD resources, delegating "assignments" to the
// structured lifecycle handlers.
func (a *app) records(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) < 2 || !resources[parts[1]] {
		write(w, 404, resp{Code: 404, Message: "unknown_resource"})
		return
	}
	kind := parts[1]
	if kind == "assignments" {
		a.assignments(w, r, parts)
		return
	}
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.list(w, r, kind)
			return
		}
		if r.Method == http.MethodPost {
			a.create(w, r, kind)
			return
		}
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detail(w, kind, id)
		case http.MethodPatch:
			a.update(w, r, kind, id)
		case http.MethodDelete:
			a.archive(w, r, kind, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) list(w http.ResponseWriter, r *http.Request, kind string) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	sort := "id DESC"
	if q.Get("sort") == "name" {
		sort = "name ASC"
	}
	where, args := "kind=? AND deleted_at IS NULL", []any{kind}
	if s := q.Get("status"); s != "" {
		where += " AND status=?"
		args = append(args, s)
	}
	if key := q.Get("q"); key != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+key+"%")
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE %s ORDER BY %s LIMIT ? OFFSET ?`, where, sort), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		_ = rows.Scan(&id, &k, &n, &s, &p, &c, &u)
		out = append(out, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) create(w http.ResponseWriter, r *http.Request, kind string) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if e := validateRecord(kind, in); len(e) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: e})
		return
	}
	p := encode(in["payload"])
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES(?,?,?,?)`, kind, in["name"], value(in["status"], "active"), p)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], "system"), "create", kind, id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detail(w http.ResponseWriter, kind string, id int) {
	row := a.db.QueryRow(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind=? AND id=? AND deleted_at IS NULL`, kind, id)
	var k, n, s, p, c, u string
	if err := row.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	data := map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}
	// shift detail surfaces every assignment and its check-in source (normal vs makeup)
	if kind == "shifts" {
		data["assignments"] = a.assignmentsForShift(id)
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: data})
}

func (a *app) update(w http.ResponseWriter, r *http.Request, kind string, id int) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if e := validateRecord(kind, in); len(e) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: e})
		return
	}
	res, err := a.db.Exec(`UPDATE records SET name=?,status=?,payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, in["name"], value(in["status"], "active"), encode(in["payload"]), kind, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(value(in["actor"], "system"), "update", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) archive(w http.ResponseWriter, r *http.Request, kind string, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	res, _ := a.db.Exec(`UPDATE records SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), kind, id)
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(actor, "archive", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "archived"})
}

// assignments handles the structured assignment resource (list / detail / create / cancel).
func (a *app) assignments(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			a.listAssignments(w, r)
		case http.MethodPost:
			in, ok := decodeBody(r)
			if !ok {
				write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
				return
			}
			a.createAssignment(w, 201, in)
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
			a.detailAssignment(w, id)
		case http.MethodPatch:
			in, ok := decodeBody(r)
			if !ok {
				write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
				return
			}
			a.patchAssignment(w, id, in)
		case http.MethodDelete:
			a.cancelAssignment(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) listAssignments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "1=1", []any{}
	if s := q.Get("shift_id"); s != "" {
		where += " AND shift_id=?"
		args = append(args, atoi(s))
	}
	if s := q.Get("volunteer_id"); s != "" {
		where += " AND volunteer_id=?"
		args = append(args, atoi(s))
	}
	if s := q.Get("status"); s != "" {
		where += " AND status=?"
		args = append(args, s)
	}
	if s := q.Get("source"); s != "" {
		where += " AND checkin_source=?"
		args = append(args, s)
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,shift_id,volunteer_id,status,COALESCE(checkin_at,''),COALESCE(checkin_source,''),COALESCE(checkin_reason,''),COALESCE(checkin_operator,''),COALESCE(complete_at,''),COALESCE(note,''),created_at,updated_at FROM assignments WHERE %s ORDER BY id DESC LIMIT ? OFFSET ?`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		as := scanAssignment(rows)
		out = append(out, a.enrichAssignment(as))
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) detailAssignment(w http.ResponseWriter, id int) {
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: a.enrichAssignment(as)})
}

// createAssignment is shared by POST /api/assignments and the assign_shift action.
func (a *app) createAssignment(w http.ResponseWriter, successStatus int, in map[string]any) {
	actor := value(in["actor"], "")
	shiftID := intID(in["shift_id"])
	if v := intID(in["target_id"]); shiftID == 0 {
		shiftID = v // accept target_id as shift alias for compatibility
	}
	volID := intID(in["volunteer_id"])
	if actor == "" || shiftID == 0 || volID == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor, shift_id and volunteer_id are required"}})
		return
	}
	note := value(in["note"], "")

	shiftName, _, payload, deleted, ok := a.getRecord("shifts", shiftID)
	if !ok || deleted {
		write(w, 404, resp{Code: 404, Message: "shift_not_found"})
		return
	}
	if _, _, _, vdel, vok := a.getRecord("volunteers", volID); !vok || vdel {
		write(w, 404, resp{Code: 404, Message: "volunteer_not_found"})
		return
	}
	start, end, slots, hasTimes := shiftFields(payload)

	// duplicate assignment for the same shift+volunteer (still active)
	var dup int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE shift_id=? AND volunteer_id=? AND status IN ('assigned','checked_in','completed')`, shiftID, volID).Scan(&dup)
	if dup > 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"volunteer already assigned to this shift"}})
		return
	}
	// slot capacity
	if slots > 0 {
		var taken int
		_ = a.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE shift_id=? AND status IN ('assigned','checked_in','completed')`, shiftID).Scan(&taken)
		if taken >= slots {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"shift slots full"}})
			return
		}
	}
	// overlap: same volunteer in two overlapping shifts at once
	if hasTimes && a.volunteerOverlaps(volID, shiftID, start, end) {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"volunteer has overlapping shift"}})
		return
	}

	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO assignments(shift_id,volunteer_id,status,note) VALUES(?,?,?,?)`, shiftID, volID, statusAssigned, note)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "assign_shift", "assignment", id, note); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	_ = shiftName
	write(w, successStatus, resp{Code: 0, Message: "assigned", Data: map[string]any{"id": id, "shift_id": shiftID, "volunteer_id": volID, "status": statusAssigned}})
}

// patchAssignment allows cancelling an assignment (and updating its note).
func (a *app) patchAssignment(w http.ResponseWriter, id int, in map[string]any) {
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	actor := value(in["actor"], "system")
	status := value(in["status"], "")
	sets := ""
	args := []any{}
	if status == statusCancelled {
		if as.Status == statusCompleted {
			write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"completed assignment cannot be cancelled"}})
			return
		}
		if as.Status == statusCancelled {
			write(w, 200, resp{Code: 0, Message: "no_change"})
			return
		}
		sets = "status=?,updated_at=CURRENT_TIMESTAMP"
		args = append(args, statusCancelled)
	}
	if note, ok := in["note"]; ok {
		if sets != "" {
			sets += ",note=?"
		} else {
			sets = "note=?,updated_at=CURRENT_TIMESTAMP"
		}
		args = append(args, valueAny(note, ""))
	}
	if sets == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"nothing to update"}})
		return
	}
	args = append(args, id)
	res, err := a.db.Exec(fmt.Sprintf(`UPDATE assignments SET %s WHERE id=?`, sets), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(actor, "patch_assignment", "assignment", int64(id), status)
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) cancelAssignment(w http.ResponseWriter, r *http.Request, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if as.Status == statusCompleted {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"completed assignment cannot be cancelled"}})
		return
	}
	if as.Status == statusCancelled {
		write(w, 200, resp{Code: 0, Message: "no_change"})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE assignments SET status=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, statusCancelled, id); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "cancel_shift", "assignment", int64(id), ""); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "cancelled"})
}

func (a *app) doAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/actions/")
	if !actions[name] {
		write(w, 404, resp{Code: 404, Message: "unknown_action"})
		return
	}
	in, ok := decodeBody(r)
	if !ok {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"invalid json"}})
		return
	}
	switch name {
	case "assign_shift":
		a.createAssignment(w, 200, in)
	case "checkin_shift":
		a.checkin(w, in)
	case "makeup_checkin":
		a.makeupCheckin(w, in)
	case "complete_shift":
		a.complete(w, in)
	case "grant_points":
		a.grantPoints(w, in)
	}
}

// checkin performs a normal (on-time, self-scanned) check-in.
func (a *app) checkin(w http.ResponseWriter, in map[string]any) {
	actor := value(in["actor"], "")
	id := intID(in["assignment_id"])
	if actor == "" || id == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and assignment_id are required"}})
		return
	}
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "assignment_not_found"})
		return
	}
	if as.Status != statusAssigned {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"assignment is " + as.Status + ", only assigned can check in"}})
		return
	}
	now := time.Now().Format(time.RFC3339)
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE assignments SET status=?,checkin_at=?,checkin_source=?,checkin_operator=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=?`, statusCheckedIn, now, sourceNormal, actor, id, statusAssigned)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"assignment no longer assigned"}})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "checkin_shift", "assignment", int64(id), ""); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "checked_in", Data: map[string]any{"id": id, "checkin_at": now, "checkin_source": sourceNormal}})
}

// makeupCheckin records a supplementary check-in on behalf of a volunteer who was
// assigned but never checked in. After it succeeds the assignment is treated as
// checked in and may be completed and awarded points.
func (a *app) makeupCheckin(w http.ResponseWriter, in map[string]any) {
	operator := value(in["actor"], "")
	if operator == "" {
		operator = value(in["operator"], "")
	}
	id := intID(in["assignment_id"])
	checkinAt := value(in["checkin_at"], "")
	reason := value(in["reason"], "")
	if operator == "" || id == 0 || checkinAt == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor, assignment_id and checkin_at are required"}})
		return
	}
	// reason: non-empty and within the rune limit
	if strings.TrimSpace(reason) == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"reason is required"}})
		return
	}
	if utf8Len(reason) > maxReasonRunes {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{fmt.Sprintf("reason too long, max %d characters", maxReasonRunes)}})
		return
	}
	ct, err := time.Parse(time.RFC3339, checkinAt)
	if err != nil {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"checkin_at must be RFC3339"}})
		return
	}
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "assignment_not_found"})
		return
	}
	if as.Status != statusAssigned {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{fmt.Sprintf("assignment is %s, only assigned can be made up", as.Status)}})
		return
	}
	_, _, payload, deleted, ok := a.getRecord("shifts", as.ShiftID)
	if !ok || deleted {
		write(w, 404, resp{Code: 404, Message: "shift_not_found"})
		return
	}
	start, end, _, hasTimes := shiftFields(payload)
	if !hasTimes || start.IsZero() || end.IsZero() {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"shift has no start_at/end_at to validate the makeup window"}})
		return
	}
	earliest := start.Add(-makeupBeforeShift)
	latest := end.Add(makeupAfterShift)
	if ct.Before(earliest) || ct.After(latest) {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{fmt.Sprintf("checkin_at must be within %s before shift start and %s after shift end", makeupBeforeShift, makeupAfterShift)}})
		return
	}

	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE assignments SET status=?,checkin_at=?,checkin_source=?,checkin_reason=?,checkin_operator=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=?`, statusCheckedIn, checkinAt, sourceMakeup, reason, operator, id, statusAssigned)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"assignment no longer assigned"}})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, operator, "makeup_checkin", "assignment", int64(id), reason); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "makeup_checked_in", Data: map[string]any{"id": id, "checkin_at": checkinAt, "checkin_source": sourceMakeup, "checkin_reason": reason, "checkin_operator": operator}})
}

// complete marks a checked-in assignment as finished, enabling points to be granted.
func (a *app) complete(w http.ResponseWriter, in map[string]any) {
	actor := value(in["actor"], "")
	id := intID(in["assignment_id"])
	if actor == "" || id == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and assignment_id are required"}})
		return
	}
	as, ok := a.getAssignment(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "assignment_not_found"})
		return
	}
	if as.Status != statusCheckedIn {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"assignment is " + as.Status + ", only checked_in can complete"}})
		return
	}
	now := time.Now().Format(time.RFC3339)
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE assignments SET status=?,complete_at=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND status=?`, statusCompleted, now, id, statusCheckedIn)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"assignment no longer checked_in"}})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "complete_shift", "assignment", int64(id), ""); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "completed", Data: map[string]any{"id": id, "complete_at": now}})
}

// grantPoints records a points entry for a volunteer (typically after completing a shift).
func (a *app) grantPoints(w http.ResponseWriter, in map[string]any) {
	actor := value(in["actor"], "")
	volID := intID(in["volunteer_id"])
	amount := intID(in["amount"])
	if actor == "" || volID == 0 || amount <= 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor, volunteer_id and a positive amount are required"}})
		return
	}
	if _, _, _, vdel, vok := a.getRecord("volunteers", volID); !vok || vdel {
		write(w, 404, resp{Code: 404, Message: "volunteer_not_found"})
		return
	}
	note := value(in["note"], "")
	payload := map[string]any{"volunteer_id": volID, "amount": amount, "assignment_id": intID(in["assignment_id"]), "source": "shift"}
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES(?,?,?,?)`, "points", fmt.Sprintf("points#vol%d#%d", volID, amount), "active", encode(payload))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	pid, _ := res.LastInsertId()
	a.audit(actor, "grant_points", "points", pid, note)
	write(w, 200, resp{Code: 0, Message: "granted", Data: map[string]any{"id": pid, "volunteer_id": volID, "amount": amount}})
}

// checkins lists check-in events (assignments that have been checked in), filterable by source.
func (a *app) checkins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where := "checkin_at IS NOT NULL AND checkin_at<>''"
	args := []any{}
	switch q.Get("source") {
	case sourceNormal, sourceMakeup:
		where += " AND checkin_source=?"
		args = append(args, q.Get("source"))
	case "":
		// all sources
	default:
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"source must be normal, makeup or empty"}})
		return
	}
	if s := q.Get("shift_id"); s != "" {
		where += " AND shift_id=?"
		args = append(args, atoi(s))
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,shift_id,volunteer_id,status,COALESCE(checkin_at,''),COALESCE(checkin_source,''),COALESCE(checkin_reason,''),COALESCE(checkin_operator,''),COALESCE(complete_at,''),COALESCE(note,''),created_at,updated_at FROM assignments WHERE %s ORDER BY checkin_at DESC LIMIT ? OFFSET ?`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		as := scanAssignment(rows)
		out = append(out, a.enrichAssignment(as))
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, _ := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	defer rows.Close()
	counts := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		_ = rows.Scan(&k, &s, &c)
		counts = append(counts, map[string]any{"kind": k, "status": s, "count": c})
	}
	now := time.Now()
	monthCount := 0
	byOperator := map[string]int{}
	mrows, _ := a.db.Query(`SELECT checkin_at,COALESCE(checkin_operator,'') FROM assignments WHERE checkin_source='makeup' AND checkin_at<>''`)
	if mrows != nil {
		for mrows.Next() {
			var at, op string
			_ = mrows.Scan(&at, &op)
			if t, err := time.Parse(time.RFC3339, at); err == nil && t.Year() == now.Year() && t.Month() == now.Month() {
				monthCount++
				if op != "" {
					byOperator[op]++
				}
			}
		}
		mrows.Close()
	}
	ops := make([]map[string]any, 0, len(byOperator))
	for op, c := range byOperator {
		ops = append(ops, map[string]any{"operator": op, "count": c})
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i]["count"].(int) != ops[j]["count"].(int) {
			return ops[i]["count"].(int) > ops[j]["count"].(int)
		}
		return ops[i]["operator"].(string) < ops[j]["operator"].(string)
	})
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"counts": counts,
		"makeup": map[string]any{
			"month_count": monthCount,
			"by_operator": ops,
		},
	}})
}

// ---- helpers ----

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

func (a *app) getRecord(kind string, id int) (name, status, payload string, deleted bool, ok bool) {
	var del sql.NullString
	err := a.db.QueryRow(`SELECT name,status,payload,deleted_at FROM records WHERE kind=? AND id=?`, kind, id).Scan(&name, &status, &payload, &del)
	if err != nil {
		return "", "", "", false, false
	}
	return name, status, payload, del.Valid && del.String != "", true
}

func (a *app) getAssignment(id int) (*assignment, bool) {
	row := a.db.QueryRow(`SELECT id,shift_id,volunteer_id,status,COALESCE(checkin_at,''),COALESCE(checkin_source,''),COALESCE(checkin_reason,''),COALESCE(checkin_operator,''),COALESCE(complete_at,''),COALESCE(note,''),created_at,updated_at FROM assignments WHERE id=?`, id)
	as := &assignment{}
	err := row.Scan(&as.ID, &as.ShiftID, &as.VolunteerID, &as.Status, &as.CheckinAt, &as.CheckinSource, &as.CheckinReason, &as.CheckinOperator, &as.CompleteAt, &as.Note, &as.CreatedAt, &as.UpdatedAt)
	if err != nil {
		return nil, false
	}
	return as, true
}

func (a *app) assignmentsForShift(shiftID int) []map[string]any {
	rows, err := a.db.Query(`SELECT id,shift_id,volunteer_id,status,COALESCE(checkin_at,''),COALESCE(checkin_source,''),COALESCE(checkin_reason,''),COALESCE(checkin_operator,''),COALESCE(complete_at,''),COALESCE(note,''),created_at,updated_at FROM assignments WHERE shift_id=? ORDER BY id ASC`, shiftID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		out = append(out, a.enrichAssignment(scanAssignment(rows)))
	}
	return out
}

func (a *app) enrichAssignment(as *assignment) map[string]any {
	m := map[string]any{
		"id":               as.ID,
		"shift_id":         as.ShiftID,
		"volunteer_id":     as.VolunteerID,
		"status":           as.Status,
		"checkin_at":       as.CheckinAt,
		"checkin_source":   as.CheckinSource,
		"checkin_reason":   as.CheckinReason,
		"checkin_operator": as.CheckinOperator,
		"complete_at":      as.CompleteAt,
		"note":             as.Note,
		"created_at":       as.CreatedAt,
		"updated_at":       as.UpdatedAt,
	}
	if n := a.recordName("shifts", as.ShiftID); n != "" {
		m["shift_name"] = n
	}
	if n := a.recordName("volunteers", as.VolunteerID); n != "" {
		m["volunteer_name"] = n
	}
	return m
}

func (a *app) recordName(kind string, id int) string {
	var name string
	if a.db.QueryRow(`SELECT name FROM records WHERE kind=? AND id=?`, kind, id).Scan(&name) != nil {
		return ""
	}
	return name
}

// volunteerOverlaps reports whether the volunteer has another active assignment
// whose shift time overlaps the given [start,end) interval.
func (a *app) volunteerOverlaps(volID, shiftID int, start, end time.Time) bool {
	rows, err := a.db.Query(`SELECT shift_id FROM assignments WHERE volunteer_id=? AND status IN ('assigned','checked_in')`, volID)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var sid int
		_ = rows.Scan(&sid)
		if sid == shiftID {
			continue
		}
		_, _, p, _, ok := a.getRecord("shifts", sid)
		if !ok {
			continue
		}
		s2, e2, _, has := shiftFields(p)
		if !has || s2.IsZero() || e2.IsZero() {
			continue
		}
		if start.Before(e2) && s2.Before(end) {
			return true
		}
	}
	return false
}

func scanAssignment(rows *sql.Rows) *assignment {
	as := &assignment{}
	_ = rows.Scan(&as.ID, &as.ShiftID, &as.VolunteerID, &as.Status, &as.CheckinAt, &as.CheckinSource, &as.CheckinReason, &as.CheckinOperator, &as.CompleteAt, &as.Note, &as.CreatedAt, &as.UpdatedAt)
	return as
}

// shiftFields parses a shift record payload for its time window and slot capacity.
func shiftFields(payload string) (start, end time.Time, slots int, hasTimes bool) {
	var p map[string]any
	if json.Unmarshal([]byte(payload), &p) != nil {
		return
	}
	slots = int(num(p["slots"]))
	if slots < 0 {
		slots = 0
	}
	if s, ok := p["start_at"].(string); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			start = t
			hasTimes = true
		}
	}
	if e, ok := p["end_at"].(string); ok {
		if t, err := time.Parse(time.RFC3339, e); err == nil {
			end = t
		}
	}
	return
}

// validateRecord applies light resource-specific validation without breaking the
// existing permissive create flow (shifts may still be created without times).
func validateRecord(kind string, in map[string]any) []string {
	errs := []string{}
	if kind == "shifts" {
		p, _ := in["payload"].(map[string]any)
		if p != nil {
			if s, ok := p["slots"].(float64); ok && s <= 0 {
				errs = append(errs, "slots must be positive")
			}
			st, sOK := p["start_at"].(string)
			et, eOK := p["end_at"].(string)
			if sOK && eOK {
				stt, err1 := time.Parse(time.RFC3339, st)
				ett, err2 := time.Parse(time.RFC3339, et)
				if err1 == nil && err2 == nil && !ett.After(stt) {
					errs = append(errs, "end_at must be after start_at")
				}
			}
		}
	}
	return errs
}

func readBody(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	errs := []string{}
	if strings.TrimSpace(value(in["name"], "")) == "" {
		errs = append(errs, "name is required")
	}
	if len(value(in["name"], "")) > 80 {
		errs = append(errs, "name too long")
	}
	return in, errs
}

func decodeBody(r *http.Request) (map[string]any, bool) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		if errors.Is(err, io.EOF) {
			return map[string]any{}, true
		}
		return nil, false
	}
	return in, true
}

func write(w http.ResponseWriter, status int, v resp) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func bad(w http.ResponseWriter, msg string) {
	write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{msg}})
}
func split(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func clamp(s string, d, max int) int {
	n, _ := strconv.Atoi(s)
	if n < 1 {
		return d
	}
	if n > max {
		return max
	}
	return n
}
func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
func value(v any, d string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return d
}
func valueAny(v any, d string) string { return value(v, d) }
func num(v any) int                   { f, _ := v.(float64); return int(f) }
func intID(v any) int                 { return num(v) }
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func raw(s string) any {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return map[string]any{}
	}
	return v
}
func encode(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if errors.Is(err, nil) {
		return string(b)
	}
	return "{}"
}
func utf8Len(s string) int {
	var n int
	for range s {
		n++
	}
	return n
}
