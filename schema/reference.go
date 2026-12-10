package schema

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// scratchPrefix starts the name of every scratch database a declarative run creates;
// the live database's OID follows it, so a run removes only its own database's orphans.
const scratchPrefix = "zentoris_scratch_"

// pinnedSettings are the session settings every declarative migration session and every
// replay of a declared schema runs under, so that names resolve and constants parse the
// same way on the live and the scratch database, whatever the database's or role's
// defaults.
var pinnedSettings = [][2]string{
	{"search_path", "public"},
	{"TimeZone", "UTC"},
	{"DateStyle", "ISO, MDY"},
	{"check_function_bodies", "off"},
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

// sweepScratch removes, at the start of a declarative run, the scratch databases an
// earlier run of this database left behind. The run holds the database's run lock, so
// none of them is in use. One that cannot be dropped is left for a later run.
func (r *runner) sweepScratch(ctx context.Context) error {
	rows, err := r.query(ctx, `SELECT oid::pg_catalog.text FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database()`)
	if err != nil {
		return err
	}
	r.scratchPrefix = scratchPrefix + rows[0][0] + "_"
	rows, err = r.query(ctx, `SELECT datname::pg_catalog.text FROM pg_catalog.pg_database
WHERE pg_catalog.starts_with(datname::pg_catalog.text, $1) ORDER BY 1`, r.scratchPrefix)
	if err != nil {
		return err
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

// dropScratch drops scratch database name; name is always one the run generated or read
// with its prefix, so it is quoted but never caller text.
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

// createScratchQuery renders, on the server, the CREATE DATABASE of a scratch database
// ($1) with the encoding and locale of the current database, from template0; one query
// per range of server majors, whose pg_database columns differ.
func createScratchQuery(major int) string {
	base := `pg_catalog.format('CREATE DATABASE %I TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L', $1::pg_catalog.text,
	pg_catalog.pg_encoding_to_char(encoding), datcollate, datctype)`
	switch {
	case major >= 17:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', datlocale) OPERATOR(pg_catalog.||) coalesce(pg_catalog.format(' ICU_RULES %L', daticurules), '')
		WHEN 'b' THEN pg_catalog.format(' LOCALE_PROVIDER builtin BUILTIN_LOCALE %L', datlocale)
		ELSE ' LOCALE_PROVIDER libc' END`
	case major == 16:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', daticulocale) OPERATOR(pg_catalog.||) coalesce(pg_catalog.format(' ICU_RULES %L', daticurules), '')
		ELSE ' LOCALE_PROVIDER libc' END`
	case major == 15:
		base += ` OPERATOR(pg_catalog.||) CASE datlocprovider
		WHEN 'i' THEN pg_catalog.format(' LOCALE_PROVIDER icu ICU_LOCALE %L', daticulocale)
		ELSE ' LOCALE_PROVIDER libc' END`
	}
	return `SELECT ` + base + ` FROM pg_catalog.pg_database WHERE datname OPERATOR(pg_catalog.=) pg_catalog.current_database()`
}

// declaredError is a statement of a declared schema that failed on the scratch database.
type declaredError struct {
	ref  string
	stmt int
	err  error
}

func (e *declaredError) Error() string { return "schema: a declared statement failed" }
func (e *declaredError) Unwrap() error { return e.err }

// references builds the reference schema of each version that has none yet. It ends
// the run and returns false when one cannot be built.
func (r *runner) references(ctx context.Context, versions []*declVersion) bool {
	for _, v := range versions {
		if v.ref != nil {
			continue
		}
		if c := r.decl.refs[v.DeclaredHash]; c != nil {
			v.ref = c
			continue
		}
		if v.Declared == nil {
			r.refuse(RunError{File: v.Ref, Message: fmt.Sprintf("the input does not hold version %s's declared schema, which the run needs to verify the version's step", v.Ref)})
			return false
		}
		begin := time.Now()
		c, err := r.buildReference(ctx, v)
		var pgErr *pgconn.PgError
		var decl *declaredError
		switch {
		case err == nil:
		case errors.As(err, &decl) && errors.As(err, &pgErr) && ctx.Err() == nil:
			e := filterError(decl.err, declaredName(decl.ref), decl.stmt)
			e.Code = CodeDeclaredFailed
			e.Message = fmt.Sprintf("version %s's declared schema does not load on a scratch database on this server, so its reference schema cannot be built", decl.ref)
			r.refuse(e)
			return false
		case errors.As(err, &pgErr) && pgErr.Code == "42501" && ctx.Err() == nil:
			r.refuse(RunError{SQLState: pgErr.Code, Condition: conditionNames[pgErr.Code], Code: CodeNoCreateDB,
				Message: "the run's role cannot create a database: it needs CREATEDB to build each version's reference schema on a scratch database before it changes this one; grant it with ALTER ROLE ... CREATEDB"})
			return false
		default:
			r.fail(filterError(err, "", 0))
			return false
		}
		v.ref = c
		r.decl.refs[v.DeclaredHash] = c
		r.logf("built the reference schema of %s on a scratch database: %d statements in %dms", v.Ref, len(v.declared), time.Since(begin).Milliseconds())
	}
	return true
}

// buildReference replays version v's declared schema on a new scratch database of the
// same server, statement by statement under the pinned settings, reads its catalog and
// drops the database again on every path.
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
		rows, err = r.query(ctx, createScratchQuery(num/10000), name)
		if err != nil {
			return err
		}
		// CREATE DATABASE is the role's own statement: a missing CREATEDB must keep its SQLSTATE.
		if _, _, err := execParams(ctx, r.pc, rows[0][0]); err != nil {
			return err
		}
		created = true
		return nil
	}); err != nil {
		return nil, err
	}
	cfg := r.cfg.Copy()
	cfg.Database = name
	c, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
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
	if _, err := query(ctx, `SELECT pg_catalog.set_config('lock_timeout', '0', false), pg_catalog.set_config('statement_timeout', '0', false)`); err != nil {
		return nil, err
	}
	for k, s := range v.declared {
		if _, _, err := execParams(ctx, c, s.SQL); err != nil {
			return nil, &declaredError{ref: v.Ref, stmt: k + 1, err: err}
		}
	}
	if _, err := query(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
		return nil, err
	}
	cat, err := readCatalog(ctx, sessionCatalogQuery(c), r.decl.ns)
	_, _ = query(ctx, `ROLLBACK`)
	return cat, err
}
