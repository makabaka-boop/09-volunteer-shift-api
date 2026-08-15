package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "volunteer shift api"
	port        = "8114"
	defaultDB   = "/data/shifts.db"
)

var resources = map[string]bool{"volunteers": true, "skills": true, "shifts": true, "assignments": true, "points": true}
var actions = map[string]bool{"assign_shift": true, "checkin_shift": true, "complete_shift": true, "grant_points": true}
var seedKind = "skills"
var seeds = []string{"秩序引导", "信息登记", "物资整理"}

type app struct{ db *sql.DB }
type resp struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    any      `json:"data,omitempty"`
	Errors  []string `json:"errors,omitempty"`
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
	// _txlock=immediate makes every transaction BEGIN IMMEDIATE, acquiring the
	// write lock before any read. This serializes the read-check-write sequences
	// used by the exchange module (apply/cancel) and prevents concurrent
	// overselling and duplicate point deduction at the database level.
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	a := &app{db: db}
	return a, a.migrate()
}

func (a *app) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS audit_logs(id INTEGER PRIMARY KEY AUTOINCREMENT,actor TEXT NOT NULL,action TEXT NOT NULL,kind TEXT,target_id INTEGER,note TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		// Structured tables for the points-exchange module (iteration 3).
		// point_balances tracks each volunteer's spendable points; grant_points
		// credits it, exchange redemptions debit it, cancellations restore it.
		`CREATE TABLE IF NOT EXISTS point_balances(volunteer_id INTEGER PRIMARY KEY,balance INTEGER NOT NULL DEFAULT 0,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS legacy_point_migrations(record_id INTEGER PRIMARY KEY,volunteer_id INTEGER NOT NULL,points INTEGER NOT NULL,migrated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		// exchange_items is the redeemable catalog maintained by admins.
		`CREATE TABLE IF NOT EXISTS exchange_items(id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT NOT NULL,required_points INTEGER NOT NULL,stock INTEGER NOT NULL DEFAULT 0,enabled INTEGER NOT NULL DEFAULT 1,note TEXT NOT NULL DEFAULT '',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		// exchange_records holds every redemption request and its lifecycle.
		`CREATE TABLE IF NOT EXISTS exchange_records(id INTEGER PRIMARY KEY AUTOINCREMENT,volunteer_id INTEGER NOT NULL,item_id INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'pending',points_cost INTEGER NOT NULL,note TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE INDEX IF NOT EXISTS idx_exchange_records_volunteer ON exchange_records(volunteer_id)`,
		`CREATE INDEX IF NOT EXISTS idx_exchange_records_item ON exchange_records(item_id)`,
		`CREATE INDEX IF NOT EXISTS idx_exchange_records_status ON exchange_records(status)`,
		// Partial unique index: at most one pending record per (volunteer, item).
		// Backed by BEGIN IMMEDIATE transactions this enforces, at the database
		// level, the "no duplicate pending application / no duplicate deduction"
		// rule even under concurrent requests.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_exchange_pending_unique ON exchange_records(volunteer_id, item_id) WHERE status='pending'`,
	}
	for _, s := range stmts {
		if _, err := a.db.Exec(s); err != nil {
			return err
		}
	}
	if err := a.migrateLegacyPoints(); err != nil {
		return err
	}
	for _, n := range seeds {
		_, _ = a.db.Exec(`INSERT INTO records(kind,name,status,payload) SELECT ?,?,'active','{}' WHERE NOT EXISTS(SELECT 1 FROM records WHERE kind=? AND name=? AND deleted_at IS NULL)`, seedKind, n, seedKind, n)
	}
	return nil
}

func (a *app) migrateLegacyPoints() error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id,payload FROM records WHERE kind='points' AND deleted_at IS NULL`)
	if err != nil {
		return err
	}
	type legacyPoint struct {
		id      int
		payload string
	}
	legacy := []legacyPoint{}
	for rows.Next() {
		var point legacyPoint
		if err := rows.Scan(&point.id, &point.payload); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, point)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, point := range legacy {
		var payload map[string]any
		if json.Unmarshal([]byte(point.payload), &payload) != nil {
			continue
		}
		volunteerID := toInt(payload["volunteer_id"])
		if volunteerID == 0 {
			volunteerID = toInt(payload["target_id"])
		}
		points := toInt(payload["points"])
		if points == 0 {
			points = toInt(payload["amount"])
		}
		if volunteerID <= 0 || points == 0 {
			continue
		}
		res, err := tx.Exec(`INSERT INTO legacy_point_migrations(record_id,volunteer_id,points) VALUES(?,?,?) ON CONFLICT(record_id) DO NOTHING`, point.id, volunteerID, points)
		if err != nil {
			return err
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO point_balances(volunteer_id,balance,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(volunteer_id) DO UPDATE SET balance=balance+excluded.balance,updated_at=CURRENT_TIMESTAMP`, volunteerID, points); err != nil {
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
	case strings.HasPrefix(r.URL.Path, "/api/actions/"):
		a.doAction(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/exchange_items"):
		a.exchangeItems(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/exchange_records"):
		a.exchangeRecords(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		a.records(w, r)
	default:
		write(w, 404, resp{Code: 404, Message: "not_found"})
	}
}

func (a *app) records(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) < 2 || !resources[parts[1]] {
		write(w, 404, resp{Code: 404, Message: "unknown_resource"})
		return
	}
	kind := parts[1]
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
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}})
}

func (a *app) update(w http.ResponseWriter, r *http.Request, kind string, id int) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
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
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		bad(w, "invalid json")
		return
	}
	actor, target := value(in["actor"], ""), int64(num(in["target_id"]))
	if actor == "" || target == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and target_id are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	switch name {
	case "grant_points":
		points := int64(num(in["points"]))
		if points <= 0 {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"points must be a positive integer"}})
			return
		}
		if _, err = tx.Exec(`INSERT INTO point_balances(volunteer_id,balance,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(volunteer_id) DO UPDATE SET balance=balance+excluded.balance, updated_at=CURRENT_TIMESTAMP`, target, points); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, name, "action", target, value(in["note"], "")); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "done"})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, _ := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	defer rows.Close()
	records := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		_ = rows.Scan(&k, &s, &c)
		records = append(records, map[string]any{"kind": k, "status": s, "count": c})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"records":  records,
		"exchange": a.exchangeStats(),
	}})
}

// exchangeStats aggregates the exchange-module metrics surfaced by /api/stats:
// the popular-item ranking (by redemption count, excluding cancelled records)
// and the total points currently consumed (deducted but not restored).
func (a *app) exchangeStats() map[string]any {
	top := []map[string]any{}
	rows, err := a.db.Query(`SELECT i.id,i.name,COUNT(r.id) AS cnt,COALESCE(SUM(r.points_cost),0) FROM exchange_items i LEFT JOIN exchange_records r ON r.item_id=i.id AND r.status!='cancelled' WHERE i.deleted_at IS NULL GROUP BY i.id,i.name ORDER BY cnt DESC,i.id ASC LIMIT 10`)
	if err == nil {
		for rows.Next() {
			var id, cnt, pts int
			var name string
			_ = rows.Scan(&id, &name, &cnt, &pts)
			top = append(top, map[string]any{"item_id": id, "name": name, "count": cnt, "points": pts})
		}
		rows.Close()
	}
	var consumed, total int
	_ = a.db.QueryRow(`SELECT COALESCE(SUM(points_cost),0),COUNT(*) FROM exchange_records WHERE status!='cancelled'`).Scan(&consumed, &total)
	byStatus := map[string]int{"pending": 0, "issued": 0, "cancelled": 0}
	sr, _ := a.db.Query(`SELECT status,COUNT(*) FROM exchange_records GROUP BY status`)
	if sr != nil {
		for sr.Next() {
			var s string
			var c int
			_ = sr.Scan(&s, &c)
			byStatus[s] = c
		}
		sr.Close()
	}
	return map[string]any{"top_items": top, "points_consumed": consumed, "total_records": total, "by_status": byStatus}
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

// auditTx writes an audit log entry within an ongoing transaction so the log
// and the data change commit (or roll back) together.
func auditTx(tx *sql.Tx, actor, action, kind string, id int64, note string) error {
	_, err := tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
	return err
}

// ---- points-exchange module: redeemable catalog (exchange_items) ----

func (a *app) exchangeItems(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.listExchangeItems(w, r)
			return
		}
		if r.Method == http.MethodPost {
			a.createExchangeItem(w, r)
			return
		}
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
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
			a.detailExchangeItem(w, id)
		case http.MethodPatch:
			a.updateExchangeItem(w, r, id)
		case http.MethodDelete:
			a.archiveExchangeItem(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) listExchangeItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "deleted_at IS NULL", []any{}
	if s := q.Get("enabled"); s != "" {
		if v, ok := enabledFilter(s); ok {
			where += " AND enabled=?"
			args = append(args, v)
		}
	}
	if key := q.Get("q"); key != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+key+"%")
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,name,required_points,stock,enabled,note,created_at,updated_at FROM exchange_items WHERE %s ORDER BY id DESC LIMIT ? OFFSET ?`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, rp, st, en int
		var n, note, c, u string
		_ = rows.Scan(&id, &n, &rp, &st, &en, &note, &c, &u)
		out = append(out, map[string]any{"id": id, "name": n, "required_points": rp, "stock": st, "enabled": en == 1, "note": note, "created_at": c, "updated_at": u})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) createExchangeItem(w http.ResponseWriter, r *http.Request) {
	in, err := decode(r)
	if err != nil {
		bad(w, "invalid json")
		return
	}
	if errs := validateItem(in); len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	res, err := a.db.Exec(`INSERT INTO exchange_items(name,required_points,stock,enabled,note) VALUES(?,?,?,?,?)`,
		value(in["name"], ""), toInt(in["required_points"]), toInt(in["stock"]), toBit(itemEnabled(in)), value(in["note"], ""))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], "system"), "create", "exchange_items", id, value(in["note"], ""))
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detailExchangeItem(w http.ResponseWriter, id int) {
	row := a.db.QueryRow(`SELECT id,name,required_points,stock,enabled,note,created_at,updated_at FROM exchange_items WHERE id=? AND deleted_at IS NULL`, id)
	var rid, rp, st, en int
	var n, note, c, u string
	if err := row.Scan(&rid, &n, &rp, &st, &en, &note, &c, &u); err != nil {
		write(w, 404, resp{Code: 404, Message: "item_not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"id": rid, "name": n, "required_points": rp, "stock": st, "enabled": en == 1, "note": note, "created_at": c, "updated_at": u}})
}

func (a *app) updateExchangeItem(w http.ResponseWriter, r *http.Request, id int) {
	in, err := decode(r)
	if err != nil {
		bad(w, "invalid json")
		return
	}
	if errs := validateItem(in); len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	res, err := a.db.Exec(`UPDATE exchange_items SET name=?,required_points=?,stock=?,enabled=?,note=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND deleted_at IS NULL`,
		value(in["name"], ""), toInt(in["required_points"]), toInt(in["stock"]), toBit(itemEnabled(in)), value(in["note"], ""), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "item_not_found"})
		return
	}
	a.audit(value(in["actor"], "system"), "update", "exchange_items", int64(id), value(in["note"], ""))
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) archiveExchangeItem(w http.ResponseWriter, r *http.Request, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	res, _ := a.db.Exec(`UPDATE exchange_items SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), id)
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "item_not_found"})
		return
	}
	a.audit(actor, "archive", "exchange_items", int64(id), "")
	write(w, 200, resp{Code: 0, Message: "archived"})
}

// ---- points-exchange module: redemption records (exchange_records) ----

func (a *app) exchangeRecords(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.listExchangeRecords(w, r)
			return
		}
		if r.Method == http.MethodPost {
			a.applyExchange(w, r)
			return
		}
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		if r.Method == http.MethodGet {
			a.detailExchangeRecord(w, id)
			return
		}
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	if len(parts) == 4 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch parts[3] {
		case "issue":
			if r.Method != http.MethodPost {
				write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
				return
			}
			a.issueExchange(w, r, id)
		case "cancel":
			if r.Method != http.MethodPost {
				write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
				return
			}
			a.cancelExchange(w, r, id)
		default:
			write(w, 404, resp{Code: 404, Message: "not_found"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) listExchangeRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "1=1", []any{}
	if v := q.Get("volunteer_id"); v != "" {
		if id, err := strconv.Atoi(v); err == nil && id > 0 {
			where += " AND r.volunteer_id=?"
			args = append(args, id)
		}
	}
	if v := q.Get("item_id"); v != "" {
		if id, err := strconv.Atoi(v); err == nil && id > 0 {
			where += " AND r.item_id=?"
			args = append(args, id)
		}
	}
	if s := q.Get("status"); s != "" {
		where += " AND r.status=?"
		args = append(args, s)
	}
	if d := q.Get("date_from"); d != "" {
		where += " AND r.created_at>=?"
		args = append(args, d)
	}
	if d := q.Get("date_to"); d != "" {
		where += " AND r.created_at<=?"
		args = append(args, d)
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT r.id,r.volunteer_id,r.item_id,r.status,r.points_cost,r.note,r.created_at,r.updated_at,i.name,v.name FROM exchange_records r LEFT JOIN exchange_items i ON i.id=r.item_id LEFT JOIN records v ON v.id=r.volunteer_id AND v.kind='volunteers' WHERE %s ORDER BY r.id DESC LIMIT ? OFFSET ?`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, vid, iid, cost int
		var status, note, c, u, in, vn sql.NullString
		_ = rows.Scan(&id, &vid, &iid, &status, &cost, &note, &c, &u, &in, &vn)
		row := map[string]any{"id": id, "volunteer_id": vid, "item_id": iid, "status": status.String, "points_cost": cost, "note": note.String, "created_at": c.String, "updated_at": u.String, "item_name": in.String, "volunteer_name": vn.String}
		out = append(out, row)
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) detailExchangeRecord(w http.ResponseWriter, id int) {
	row := a.db.QueryRow(`SELECT r.id,r.volunteer_id,r.item_id,r.status,r.points_cost,r.note,r.created_at,r.updated_at,i.name,v.name FROM exchange_records r LEFT JOIN exchange_items i ON i.id=r.item_id LEFT JOIN records v ON v.id=r.volunteer_id AND v.kind='volunteers' WHERE r.id=?`, id)
	var rid, vid, iid, cost int
	var status, note, c, u, in, vn sql.NullString
	if err := row.Scan(&rid, &vid, &iid, &status, &cost, &note, &c, &u, &in, &vn); err != nil {
		write(w, 404, resp{Code: 404, Message: "record_not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"id": rid, "volunteer_id": vid, "item_id": iid, "status": status.String, "points_cost": cost, "note": note.String, "created_at": c.String, "updated_at": u.String, "item_name": in.String, "volunteer_name": vn.String}})
}

// applyExchange debits the volunteer's points and the item's stock and creates
// a pending redemption record. The whole check-and-mutate sequence runs inside
// a single BEGIN IMMEDIATE transaction (see _txlock in the DSN) so concurrent
// requests cannot oversell stock or double-deduct points; the partial unique
// index idx_exchange_pending_unique additionally blocks duplicate pending
// applications at the database level.
func (a *app) applyExchange(w http.ResponseWriter, r *http.Request) {
	in, err := decode(r)
	if err != nil {
		bad(w, "invalid json")
		return
	}
	actor := value(in["actor"], "system")
	volunteerID := toInt(in["volunteer_id"])
	itemID := toInt(in["item_id"])
	if volunteerID <= 0 || itemID <= 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"volunteer_id and item_id are required"}})
		return
	}
	note := value(in["note"], "")

	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()

	// Volunteer must exist and be enabled (active, not archived).
	var vStatus string
	var vDeleted sql.NullString
	err = tx.QueryRow(`SELECT status,deleted_at FROM records WHERE kind='volunteers' AND id=?`, volunteerID).Scan(&vStatus, &vDeleted)
	if err != nil || vDeleted.Valid {
		write(w, 404, resp{Code: 404, Message: "volunteer_not_found"})
		return
	}
	if vStatus != "active" {
		write(w, 400, resp{Code: 400, Message: "volunteer_disabled", Errors: []string{"volunteer is not active"}})
		return
	}

	// Item must exist, be enabled and not archived.
	var requiredPoints, stock int
	var enabled int
	var iDeleted sql.NullString
	err = tx.QueryRow(`SELECT required_points,stock,enabled,deleted_at FROM exchange_items WHERE id=?`, itemID).Scan(&requiredPoints, &stock, &enabled, &iDeleted)
	if err != nil || iDeleted.Valid {
		write(w, 404, resp{Code: 404, Message: "item_not_found"})
		return
	}
	if enabled != 1 {
		write(w, 400, resp{Code: 400, Message: "item_disabled", Errors: []string{"exchange item is disabled"}})
		return
	}
	if stock < 1 {
		write(w, 409, resp{Code: 409, Message: "out_of_stock", Errors: []string{"item has no available stock"}})
		return
	}

	// Points balance must cover the required points.
	var balance int
	if err = tx.QueryRow(`SELECT balance FROM point_balances WHERE volunteer_id=?`, volunteerID).Scan(&balance); err != nil {
		balance = 0
	}
	if balance < requiredPoints {
		write(w, 409, resp{Code: 409, Message: "insufficient_points", Errors: []string{fmt.Sprintf("need %d points, have %d", requiredPoints, balance)}})
		return
	}

	// No duplicate pending application for the same volunteer + item.
	var pending int
	_ = tx.QueryRow(`SELECT COUNT(*) FROM exchange_records WHERE volunteer_id=? AND item_id=? AND status='pending'`, volunteerID, itemID).Scan(&pending)
	if pending > 0 {
		write(w, 409, resp{Code: 409, Message: "pending_exists", Errors: []string{"a pending application already exists for this volunteer and item"}})
		return
	}

	// Debit stock (guarded by stock>=1 so a race still cannot drive it negative).
	res, err := tx.Exec(`UPDATE exchange_items SET stock=stock-1,updated_at=CURRENT_TIMESTAMP WHERE id=? AND stock>=1`, itemID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "out_of_stock", Errors: []string{"item has no available stock"}})
		return
	}

	// Debit points (guarded by balance>=cost; 0 rows means insufficient).
	res, err = tx.Exec(`UPDATE point_balances SET balance=balance-?,updated_at=CURRENT_TIMESTAMP WHERE volunteer_id=? AND balance>=?`, requiredPoints, volunteerID, requiredPoints)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "insufficient_points", Errors: []string{"points balance too low"}})
		return
	}

	// Create the pending record; the partial unique index is the last line of
	// defense against a duplicate pending application under concurrency.
	ins, err := tx.Exec(`INSERT INTO exchange_records(volunteer_id,item_id,status,points_cost,note) VALUES(?,?, 'pending',?,?)`, volunteerID, itemID, requiredPoints, note)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			write(w, 409, resp{Code: 409, Message: "pending_exists", Errors: []string{"a pending application already exists for this volunteer and item"}})
			return
		}
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	recordID, _ := ins.LastInsertId()

	if err = auditTx(tx, actor, "apply", "exchange_records", recordID, fmt.Sprintf("volunteer=%d item=%d points=%d", volunteerID, itemID, requiredPoints)); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": recordID, "points_cost": requiredPoints}})
}

// issueExchange marks a pending redemption as fulfilled. No stock or points
// change: both were already debited when the application was submitted.
func (a *app) issueExchange(w http.ResponseWriter, r *http.Request, id int) {
	in := decodeOptional(r)
	actor := value(in["actor"], "system")
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRow(`SELECT status FROM exchange_records WHERE id=?`, id).Scan(&status); err != nil {
		write(w, 404, resp{Code: 404, Message: "record_not_found"})
		return
	}
	if status != "pending" {
		write(w, 409, resp{Code: 409, Message: "invalid_status_transition", Errors: []string{"only pending records can be issued"}})
		return
	}
	res, err := tx.Exec(`UPDATE exchange_records SET status='issued',updated_at=CURRENT_TIMESTAMP WHERE id=? AND status='pending'`, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "invalid_status_transition", Errors: []string{"record is no longer pending"}})
		return
	}
	if err = auditTx(tx, actor, "issue", "exchange_records", int64(id), value(in["note"], "")); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "issued"})
}

// cancelExchange cancels a pending redemption and restores both the item stock
// and the volunteer's points. Issued records cannot be cancelled.
func (a *app) cancelExchange(w http.ResponseWriter, r *http.Request, id int) {
	in := decodeOptional(r)
	actor := value(in["actor"], "system")
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	var status string
	var volunteerID, itemID, cost int
	if err = tx.QueryRow(`SELECT status,volunteer_id,item_id,points_cost FROM exchange_records WHERE id=?`, id).Scan(&status, &volunteerID, &itemID, &cost); err != nil {
		write(w, 404, resp{Code: 404, Message: "record_not_found"})
		return
	}
	if status != "pending" {
		write(w, 409, resp{Code: 409, Message: "invalid_status_transition", Errors: []string{"only pending records can be cancelled"}})
		return
	}
	res, err := tx.Exec(`UPDATE exchange_records SET status='cancelled',updated_at=CURRENT_TIMESTAMP WHERE id=? AND status='pending'`, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "invalid_status_transition", Errors: []string{"record is no longer pending"}})
		return
	}
	if _, err = tx.Exec(`UPDATE exchange_items SET stock=stock+1,updated_at=CURRENT_TIMESTAMP WHERE id=?`, itemID); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if _, err = tx.Exec(`INSERT INTO point_balances(volunteer_id,balance,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(volunteer_id) DO UPDATE SET balance=balance+excluded.balance, updated_at=CURRENT_TIMESTAMP`, volunteerID, cost); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = auditTx(tx, actor, "cancel", "exchange_records", int64(id), fmt.Sprintf("restored %d points", cost)); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "cancelled"})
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

func decode(r *http.Request) (map[string]any, error) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, err
	}
	return in, nil
}

// decodeOptional is like decode but treats a missing or malformed body as an
// empty map, for endpoints whose body is purely advisory (e.g. issue/cancel).
func decodeOptional(r *http.Request) map[string]any {
	in, err := decode(r)
	if err != nil || in == nil {
		return map[string]any{}
	}
	return in
}

func validateItem(in map[string]any) []string {
	errs := []string{}
	name := strings.TrimSpace(value(in["name"], ""))
	if name == "" {
		errs = append(errs, "name is required")
	}
	if len(name) > 80 {
		errs = append(errs, "name too long")
	}
	if toInt(in["required_points"]) <= 0 {
		errs = append(errs, "required_points must be a positive integer")
	}
	if toInt(in["stock"]) < 0 {
		errs = append(errs, "stock must be a non-negative integer")
	}
	if len(value(in["note"], "")) > 200 {
		errs = append(errs, "note too long")
	}
	return errs
}

func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func boolish(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x == "true" || x == "1"
	}
	return false
}

func itemEnabled(in map[string]any) bool {
	if v, ok := in["enabled"]; ok && v != nil {
		return boolish(v)
	}
	return true
}

func toBit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func enabledFilter(s string) (int, bool) {
	switch strings.ToLower(s) {
	case "true", "1", "yes":
		return 1, true
	case "false", "0", "no":
		return 0, true
	}
	return 0, false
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
func value(v any, d string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return d
}
func num(v any) int { f, _ := v.(float64); return int(f) }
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
