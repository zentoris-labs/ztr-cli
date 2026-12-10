package schema

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// scratchPrefix plus the live database's OID names scratch databases, so a run sweeps only its own orphans.
const scratchPrefix = "zentoris_scratch_"

// pinnedSettings make names resolve and constants parse alike on the live and the scratch database.
var pinnedSettings = [][2]string{
	{"search_path", "public"},
	{"TimeZone", "UTC"},
	{"DateStyle", "ISO, MDY"},
	{"check_function_bodies", "off"},
}

// pinnedQuery reads the pinnedSettings as the session has them.
var pinnedQuery = func() string {
	cols := make([]string, len(pinnedSettings))
	for i, kv := range pinnedSettings {
		cols[i] = "pg_catalog.current_setting('" + kv[0] + "')"
	}
	return "SELECT " + strings.Join(cols, ", ")
}()

// guardQuery reads, after each replayed statement, the settings a declared function must
// leave alone: the pinned ones, the replay's limits and the role.
var guardQuery = pinnedQuery + ", pg_catalog.current_setting('lock_timeout'), pg_catalog.current_setting('statement_timeout'), pg_catalog.current_setting('role')"

// settingChanged is a replayed declared statement that changed a guarded setting.
type settingChanged struct {
	ref  string
	stmt int
}

func (e *settingChanged) Error() string {
	return "schema: a declared statement changed a pinned setting"
}

// pinSettings applies pinnedSettings to session c.
func pinSettings(ctx context.Context, c *pgconn.PgConn) error {
	for _, kv := range pinnedSettings {
		if _, _, err := execParams(ctx, c, `SELECT pg_catalog.set_config($1, $2, false)`, kv[0], kv[1]); err != nil {
			return runnerSQL(err)
		}
	}
	return nil
}

// scratchDropTimeout bounds dropping a scratch database after the run's context ended.
const scratchDropTimeout = 30 * time.Second

// replayStatementTimeout bounds each statement of a declared schema's replay: a function
// the server runs while creating an object must not hold the run.
const replayStatementTimeout = time.Minute

// sweepScratch drops earlier runs' scratch databases; the held run lock means none is in use.
func (r *runner) sweepScratch(ctx context.Context) error {
	rows, err := r.query(ctx, `SELECT oid::pg_catalog.text FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database()`)
	if err != nil {
		return err
	}
	r.scratchPrefix = scratchPrefix + rows[0][0] + "_"
	// Only a name the run generates, owned as the run creates it: the live database's owner.
	rows, err = r.query(ctx, `SELECT datname::pg_catalog.text FROM pg_catalog.pg_database
WHERE datname::pg_catalog.text OPERATOR(pg_catalog.~) ('^' OPERATOR(pg_catalog.||) $1 OPERATOR(pg_catalog.||) '[0-9a-f]{12}$')
AND datdba OPERATOR(pg_catalog.=) (SELECT datdba FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
ORDER BY 1`, r.scratchPrefix)
	if err != nil {
		return err
	}
	others, err := r.query(ctx, `SELECT pg_catalog.string_agg(datname::pg_catalog.text, ', ' ORDER BY datname) FROM pg_catalog.pg_database
WHERE datname::pg_catalog.text OPERATOR(pg_catalog.~) ('^' OPERATOR(pg_catalog.||) $1 OPERATOR(pg_catalog.||) '[0-9a-f]{12}$')
AND datdba OPERATOR(pg_catalog.<>) (SELECT datdba FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database())`, r.scratchPrefix)
	if err != nil {
		return err
	}
	if others[0][0] != "" {
		r.logf("scratch databases of this database owned by another role, which the run does not remove: %s", others[0][0])
	}
	for _, row := range rows {
		if _, _, err := execParams(ctx, r.pc, dropScratch(row[0])); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				r.logf("could not remove the scratch database %s an earlier run left (SQLSTATE %s); a later run tries again", row[0], pgErr.Code)
				continue
			}
			return err
		}
		r.logf("removed the scratch database %s an earlier run left", row[0])
	}
	return nil
}

// dropScratch drops scratch database name, which the run generated or listed by its prefix.
func dropScratch(name string) string {
	return `DROP DATABASE IF EXISTS ` + quoteIdent(name) + ` WITH (FORCE)`
}

func quoteIdent(s string) string {
	out := []byte{'"'}
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			out = append(out, '"')
		}
		out = append(out, s[i])
	}
	return string(append(out, '"'))
}

// createScratchQuery renders CREATE DATABASE $1 with the current database's encoding and locale, per major.
func createScratchQuery(major int) string {
	base := `pg_catalog.format('CREATE DATABASE %I TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L', $1::pg_catalog.text,
	pg_catalog.pg_encoding_to_char(encoding), datcollate, datctype)`
	switch {
	case major >= 17:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', datlocale) OPERATOR(pg_catalog.||) CASE WHEN daticurules IS NOT NULL THEN pg_catalog.format(' ICU_RULES %L', daticurules) ELSE '' END
		WHEN 'b' THEN pg_catalog.format(' LOCALE_PROVIDER builtin BUILTIN_LOCALE %L', datlocale)
		ELSE ' LOCALE_PROVIDER libc' END`
	case major == 16:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', daticulocale) OPERATOR(pg_catalog.||) CASE WHEN daticurules IS NOT NULL THEN pg_catalog.format(' ICU_RULES %L', daticurules) ELSE '' END
		ELSE ' LOCALE_PROVIDER libc' END`
	case major == 15:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', daticulocale)
		ELSE ' LOCALE_PROVIDER libc' END`
	}
	base += ` OPERATOR(pg_catalog.||) pg_catalog.format(' OWNER %I', pg_catalog.pg_get_userbyid(datdba))`
	return `SELECT ` + base + ` FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database()`
}

// scratchRefusal is a reason, found before the scratch database exists, that the run's
// role cannot build a reference schema.
type scratchRefusal struct {
	code, msg string
}

func (e *scratchRefusal) Error() string { return "schema: " + e.msg }

// scratchPreflight reads whether the run's role may create a database (CREATEDB) and
// give it the live database's owner: a member of it, one that may SET ROLE to it on 16+.
func (r *runner) scratchPreflight(ctx context.Context, major int) error {
	priv := "MEMBER"
	if major >= 16 {
		priv = "SET"
	}
	rows, err := r.query(ctx, `SELECT r.rolsuper OR r.rolcreatedb, pg_catalog.pg_has_role(d.datdba, $1)
FROM pg_catalog.pg_database d, pg_catalog.pg_roles r
WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database() AND r.rolname OPERATOR(pg_catalog.=) CURRENT_USER`, priv)
	switch {
	case err != nil:
		return err
	case len(rows) != 1:
		return runnerErrorf("the run's role or database is not in the catalog")
	case rows[0][0] != "t":
		return &scratchRefusal{CodeNoCreateDB, "the run's role cannot create a database: it needs CREATEDB to build each version's reference schema on a scratch database before it changes this one; grant it with ALTER ROLE ... CREATEDB"}
	case rows[0][1] != "t":
		return &scratchRefusal{CodeNotOwnerMember, "the run's role cannot create a database owned by this database's owner, which the scratch database needs so that the reference schema renders owners as this database does; grant the owner role to the run's role, or run as the owner"}
	}
	return nil
}

// warnSuperuser logs, once a run, that the run's role is a superuser or a member of one,
// which a declared function can SET ROLE to: the replay runs before any approval.
func (r *runner) warnSuperuser(ctx context.Context) error {
	if r.superChecked {
		return nil
	}
	rows, err := r.query(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles s WHERE s.rolsuper AND pg_catalog.pg_has_role(CURRENT_USER, s.oid, 'MEMBER'))`)
	if err != nil {
		return err
	}
	r.superChecked = true
	if len(rows) == 1 && rows[0][0] == "t" {
		r.logf("warning: the run's role is a superuser or a member of one, so a function a declared schema creates can run with superuser rights during its replay on a scratch database, before any approval; run as the database owner, not a member of a superuser role")
	}
	return nil
}

// copySettings gives scratch database name the defaults this database has for every
// role and for the session's role (pg_db_role_setting), set FROM CURRENT so a list keeps its items.
func (r *runner) copySettings(ctx context.Context, name string) error {
	rows, err := r.query(ctx, `SELECT s.setrole OPERATOR(pg_catalog.<>) 0, c.cfg FROM pg_catalog.pg_db_role_setting s, pg_catalog.unnest(s.setconfig) AS c(cfg)
WHERE s.setdatabase OPERATOR(pg_catalog.=) (SELECT oid FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
AND s.setrole OPERATOR(pg_catalog.=) ANY (ARRAY[0::pg_catalog.oid, (SELECT oid FROM pg_catalog.pg_roles WHERE rolname OPERATOR(pg_catalog.=) SESSION_USER)])
ORDER BY 1, 2`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		setting, value, _ := strings.Cut(row[1], "=")
		target := "DATABASE " + quoteIdent(name)
		if row[0] == "t" {
			target = "ROLE SESSION_USER IN DATABASE " + quoteIdent(name)
		}
		err := r.inTx(ctx, func() error {
			if err := r.exec(ctx, `SELECT pg_catalog.set_config($1, $2, true)`, setting, value); err != nil {
				return err
			}
			return r.exec(ctx, "ALTER "+target+" SET "+quoteIdent(setting)+" FROM CURRENT")
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && ctx.Err() == nil && (pgErr.Code == "42501" || pgErr.Code == "55P02") {
			r.logf("the scratch database does not get this database's default for %s: the run's role cannot set it (SQLSTATE %s)", boundObject(setting), pgErr.Code)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// scratchConnectError is a failure to connect to the scratch database once it exists.
type scratchConnectError struct{ err error }

func (e *scratchConnectError) Error() string {
	return "schema: the scratch database could not be reached"
}
func (e *scratchConnectError) Unwrap() error { return e.err }

// scratchCreateError is the failure of the CREATE DATABASE of a scratch database.
type scratchCreateError struct{ err error }

func (e *scratchCreateError) Error() string {
	return "schema: the scratch database could not be created"
}
func (e *scratchCreateError) Unwrap() error { return e.err }

// declaredError is a statement of a declared schema that failed on the scratch database.
type declaredError struct {
	ref  string
	stmt int
	err  error
	// extension names the extension the statement creates, if it is CREATE EXTENSION.
	extension string
}

func (e *declaredError) Error() string { return "schema: a declared statement failed" }
func (e *declaredError) Unwrap() error { return e.err }

// references builds each missing reference, ending the run and returning false when one cannot be built.
func (r *runner) references(ctx context.Context, versions []*declVersion) bool {
	for _, v := range versions {
		if v.ref != nil {
			continue
		}
		if v.Declared == nil {
			r.refuse(RunError{File: declaredName(v.Ref), Code: CodeDeclaredMissing,
				Message: fmt.Sprintf("the input does not hold version %s's declared schema, which the run needs to build the version's reference schema", v.Ref)})
			return false
		}
		if c := r.decl.refs[v.refKey()]; c != nil {
			v.ref = c
			continue
		}
		begin := time.Now()
		c, err := r.buildReference(ctx, v)
		var pgErr *pgconn.PgError
		var decl *declaredError
		var changed *settingChanged
		var pre *scratchRefusal
		var conn *scratchConnectError
		var create *scratchCreateError
		switch {
		case err == nil:
		case errors.As(err, &pre):
			r.refuse(RunError{Code: pre.code, Message: pre.msg})
			return false
		case errors.As(err, &changed):
			r.refuse(RunError{File: declaredName(changed.ref), Statement: changed.stmt, Code: CodeDeclaredFailed,
				Message: fmt.Sprintf("replaying version %s's declared schema changed a session setting the replay holds (search_path, TimeZone, DateStyle, check_function_bodies, lock_timeout, statement_timeout or role), so its reference schema cannot be trusted; a function the declared schema runs while creating an object must not change them", changed.ref)})
			return false
		case errors.As(err, &decl) && errors.As(err, &pgErr) && pgErr.Code == "55P03" && ctx.Err() == nil:
			e := filterError(decl.err, declaredName(decl.ref), decl.stmt)
			e.Message = fmt.Sprintf("a statement of version %s's declared schema waited longer than the run's lock_timeout on the scratch database; run again", decl.ref)
			r.fail(e)
			return false
		case errors.As(err, &decl) && errors.As(err, &pgErr) && pgErr.Code == "57014" && ctx.Err() == nil:
			e := filterError(decl.err, declaredName(decl.ref), decl.stmt)
			e.Code = CodeDeclaredFailed
			e.Message = fmt.Sprintf("a statement of version %s's declared schema ran longer than a declared statement may on the scratch database, so its reference schema cannot be built; creating an object of a declared schema runs no lasting work", decl.ref)
			r.refuse(e)
			return false
		case errors.As(err, &decl) && decl.extension != "" && errors.As(err, &pgErr) && pgErr.Code == "42501" && ctx.Err() == nil:
			e := filterError(decl.err, declaredName(decl.ref), decl.stmt)
			e.Code = CodeDeclaredFailed
			e.Message = fmt.Sprintf("version %s's declared schema creates the extension %s, which the run's role may not create: PostgreSQL does not mark it trusted, so only a role allowed to create it can (a superuser, or a managed service's admin role), and the reference schema is built by creating it on a scratch database; run as such a role", decl.ref, decl.extension)
			r.refuse(e)
			return false
		case errors.As(err, &decl) && errors.As(err, &pgErr) && ctx.Err() == nil:
			e := filterError(decl.err, declaredName(decl.ref), decl.stmt)
			e.Code = CodeDeclaredFailed
			e.Message = fmt.Sprintf("version %s's declared schema does not load on a scratch database on this server, so its reference schema cannot be built", decl.ref)
			r.refuse(e)
			return false
		case errors.As(err, &create) && errors.As(err, &pgErr) && pgErr.Code == "42501" && ctx.Err() == nil:
			r.refuse(RunError{SQLState: pgErr.Code, Condition: conditionNames[pgErr.Code], Code: CodeNoCreateDB,
				Message: "the run's role cannot create a database: it needs CREATEDB to build each version's reference schema on a scratch database before it changes this one; grant it with ALTER ROLE ... CREATEDB"})
			return false
		case errors.As(err, &conn) && errors.As(err, &pgErr) && pgErr.Code == "42501" && ctx.Err() == nil:
			r.refuse(RunError{SQLState: pgErr.Code, Condition: conditionNames[pgErr.Code], Code: CodeScratchNoConnect,
				Message: "the run's role may not connect to the scratch database it created (CONNECT); it needs CONNECT on new databases, which PUBLIC has unless revoked, to build each version's reference schema"})
			return false
		case errors.As(err, &conn) && errors.As(err, &pgErr) && (pgErr.Code == "28000" || pgErr.Code == "28P01") && ctx.Err() == nil:
			r.refuse(RunError{SQLState: pgErr.Code, Condition: conditionNames[pgErr.Code], Code: CodeScratchRejected,
				Message: "the server rejects the run's connection to the scratch database it created (pg_hba.conf or authentication); admit the run's role to databases named zentoris_scratch_*, as to this one"})
			return false
		default:
			r.fail(filterError(err, "", 0))
			return false
		}
		v.ref = c
		r.decl.refs[v.refKey()] = c
		r.logf("built the reference schema of %s on a scratch database: %d statements in %dms", v.Ref, len(v.declared), time.Since(begin).Milliseconds())
	}
	return true
}

// buildReference replays v's declared schema on a new scratch database, which it drops on every path.
func (r *runner) buildReference(ctx context.Context, v *declVersion) (*catalog, error) {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := r.scratchPrefix + hex.EncodeToString(b)
	created := false
	defer func() {
		if !created {
			return
		}
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scratchDropTimeout)
		defer cancel()
		if err := r.unit(dctx, true, func() error { return r.exec(dctx, dropScratch(name)) }); err != nil {
			r.logf("could not remove the scratch database %s; the next run removes it", name)
		}
	}()
	if err := r.unit(ctx, true, func() error {
		rows, err := r.query(ctx, `SELECT pg_catalog.current_setting('server_version_num')`)
		if err != nil {
			return err
		}
		num, err := strconv.Atoi(rows[0][0])
		if err != nil {
			return runnerErrorf("the server version is unreadable")
		}
		if err := r.scratchPreflight(ctx, num/10000); err != nil {
			return err
		}
		rows, err = r.query(ctx, createScratchQuery(num/10000), name)
		if err != nil {
			return err
		}
		// CREATE DATABASE is the role's own statement: a missing CREATEDB must keep its SQLSTATE.
		if _, _, err := execParams(ctx, r.pc, rows[0][0]); err != nil {
			return &scratchCreateError{err}
		}
		created = true
		return r.copySettings(ctx, name)
	}); err != nil {
		return nil, err
	}
	if h := r.in.hooks; h != nil && h.afterScratchCreate != nil {
		h.afterScratchCreate(name)
	}
	cfg := r.cfg.Copy()
	cfg.Database = name
	connect := pgconn.ConnectConfig
	if h := r.in.hooks; h != nil && h.connectScratch != nil {
		connect = h.connectScratch
	}
	c, err := connect(ctx, cfg)
	if err != nil {
		return nil, &scratchConnectError{err}
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.Close(cctx)
	}()
	query := func(ctx context.Context, sql string, args ...string) ([][]string, error) {
		rows, _, err := execParams(ctx, c, sql, args...)
		return rows, runnerSQL(err)
	}
	id, err := serverIdentity(ctx, query)
	if err != nil {
		return nil, err
	}
	if h := r.in.hooks; h != nil && h.unitServer != nil {
		id = h.unitServer(id)
	}
	if id != r.server {
		return nil, ErrOtherServer
	}
	if err := pinSettings(ctx, c); err != nil {
		return nil, err
	}
	limit := replayStatementTimeout
	if h := r.in.hooks; h != nil && h.replayStatementTimeout > 0 {
		limit = h.replayStatementTimeout
	}
	lockMs, stmtMs := strconv.FormatInt(r.lockTimeout.Milliseconds(), 10), strconv.FormatInt(limit.Milliseconds(), 10)
	// One transaction, rolled back: what a declared function does beyond the scratch
	// database while the server creates an object (a role, another database's settings) is undone.
	if _, err := query(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ`); err != nil {
		return nil, err
	}
	var guarded []string
	for k, s := range v.declared {
		// Set again each time: a declared function may have changed them for the transaction.
		if _, err := query(ctx, `SELECT pg_catalog.set_config('lock_timeout', $1, true), pg_catalog.set_config('statement_timeout', $2, true)`, lockMs, stmtMs); err != nil {
			return nil, err
		}
		if guarded == nil {
			rows, err := query(ctx, guardQuery)
			if err != nil {
				return nil, err
			}
			guarded = rows[0]
		}
		if _, _, err := execParams(ctx, c, s.SQL); err != nil {
			e := &declaredError{ref: v.Ref, stmt: k + 1, err: err}
			if w := words(s.tokens); w.up(0) == "CREATE" && w.up(1) == "EXTENSION" {
				e.extension, _ = w.name(w.skip(2, "IF", "NOT", "EXISTS"))
			}
			return nil, e
		}
		if after, err := query(ctx, guardQuery); err != nil {
			return nil, err
		} else if !slices.Equal(after[0], guarded) {
			return nil, &settingChanged{ref: v.Ref, stmt: k + 1}
		}
	}
	cat, err := readCatalog(ctx, sessionCatalogQuery(c), r.decl.ns)
	_, _ = query(ctx, `ROLLBACK`)
	return cat, err
}
