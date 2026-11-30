package control

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Project schema versions are recorded in _control so workers can distinguish
// managed customer databases from the intentionally schema-less M0 measurement
// databases. Version 5 introduced realtime/cron; version 6 added TOTP MFA;
// version 8 moved managed schemas from the customer admin to the operator;
// version 9 narrowed admin table grants and data-driven CREATE revoke; version
// 10 adds public-table API defaults and RLS for owner-created tables; version
// 11 keeps one session ID across refresh-token rotation, adds auth.jwt(),
// auth.role(), the storage path helpers and write hook, and lets the project
// admin create and update buckets; version 12 adds server-owned app metadata;
// version 13 adds sign-in audit events; version 14 adds username sign-in;
// version 15 adds SQL-callable auth administration helpers; version 16 adds
// passkey (WebAuthn) MFA factors.
const currentProjectSchemaVersion = 16

// sessionUpgradeSQL records which sign-in session each refresh token belongs
// to. Rows written before this column existed are their own session.
const sessionUpgradeSQL = `
ALTER TABLE auth.refresh_tokens ADD COLUMN IF NOT EXISTS session_id uuid;
CREATE INDEX IF NOT EXISTS refresh_tokens_session_idx ON auth.refresh_tokens ((COALESCE(session_id,id)));
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS raw_app_meta_data jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS username text;
ALTER TABLE auth.users ALTER COLUMN email DROP NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS users_username_key ON auth.users(username);
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='users_identifier_required' AND conrelid='auth.users'::regclass) THEN
    ALTER TABLE auth.users ADD CONSTRAINT users_identifier_required CHECK (email IS NOT NULL OR username IS NOT NULL);
  END IF;
END $$;
`

const signInAuditUpgradeSQL = `
CREATE TABLE IF NOT EXISTS auth.sign_in_events (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL,
  user_id uuid,
  success boolean NOT NULL,
  reason text NOT NULL,
  client_ip text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sign_in_events_created_idx ON auth.sign_in_events(created_at DESC);
REVOKE ALL ON auth.sign_in_events FROM PUBLIC;
`

var managedSchemas = []string{"auth", "storage", "realtime", "cron"}

const extensionGuardSQL = `
CREATE OR REPLACE FUNCTION pg_catalog.pibase_guard_extension_ddl() RETURNS event_trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog
AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname=session_user AND rolsuper) THEN
    RAISE EXCEPTION 'extensions can only be managed by the operator';
  END IF;
END $$;
REVOKE ALL ON FUNCTION pg_catalog.pibase_guard_extension_ddl() FROM PUBLIC;
DROP EVENT TRIGGER IF EXISTS pibase_guard_extension_ddl;
CREATE EVENT TRIGGER pibase_guard_extension_ddl
ON ddl_command_start
WHEN TAG IN ('CREATE EXTENSION','ALTER EXTENSION','DROP EXTENSION')
EXECUTE FUNCTION pg_catalog.pibase_guard_extension_ddl();

CREATE OR REPLACE FUNCTION pg_catalog.pibase_enable_public_table_rls() RETURNS event_trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog
AS $$
DECLARE command record; role_name text;
BEGIN
  IF (SELECT rolsuper FROM pg_roles WHERE rolname=session_user) THEN
    RETURN;
  END IF;
  FOR command IN SELECT * FROM pg_event_trigger_ddl_commands() LOOP
    IF command.schema_name = 'public' AND command.object_type = 'table' THEN
      EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY', command.object_identity);
    ELSIF command.schema_name = 'public' AND command.object_type = 'view' THEN
      EXECUTE format('ALTER VIEW %s SET (security_invoker = true)', command.object_identity);
    ELSIF command.schema_name = 'public' AND command.object_type = 'materialized view' THEN
      FOR role_name IN
        SELECT DISTINCT r.rolname
        FROM pg_class c
        CROSS JOIN LATERAL aclexplode(COALESCE(c.relacl, acldefault('r', c.relowner))) acl
        JOIN pg_roles r ON r.oid = acl.grantee
        WHERE c.oid = command.objid
          AND NOT r.rolsuper AND NOT r.rolbypassrls
          AND r.oid <> c.relowner
      LOOP
        EXECUTE format('REVOKE ALL PRIVILEGES ON %s FROM %I', command.object_identity, role_name);
      END LOOP;
    END IF;
  END LOOP;
END $$;
REVOKE ALL ON FUNCTION pg_catalog.pibase_enable_public_table_rls() FROM PUBLIC;
DROP EVENT TRIGGER IF EXISTS pibase_enable_public_table_rls;
CREATE EVENT TRIGGER pibase_enable_public_table_rls
ON ddl_command_end WHEN TAG IN ('CREATE TABLE','CREATE TABLE AS','SELECT INTO','CREATE VIEW','CREATE MATERIALIZED VIEW')
EXECUTE FUNCTION pg_catalog.pibase_enable_public_table_rls();
`

func managedProjectUpgradeSQL(anon, authenticated, service, admin string) string {
	q := func(role string) string { return pgx.Identifier{role}.Sanitize() }
	return `
CREATE SCHEMA IF NOT EXISTS storage;
ALTER SCHEMA storage OWNER TO CURRENT_USER;
REVOKE ALL ON SCHEMA storage FROM PUBLIC;
CREATE TABLE IF NOT EXISTS storage.buckets (
  id text PRIMARY KEY,
  name text NOT NULL UNIQUE,
  owner_id uuid,
  public boolean NOT NULL DEFAULT false,
  file_size_limit bigint,
  allowed_mime_types text[],
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS storage.objects (
  id uuid PRIMARY KEY,
  bucket_id text NOT NULL REFERENCES storage.buckets(id) ON DELETE CASCADE,
  name text NOT NULL,
  owner_id uuid,
  metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
  size bigint NOT NULL CHECK (size >= 0),
  mime_type text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE(bucket_id,name)
);
CREATE INDEX IF NOT EXISTS storage_objects_bucket_idx ON storage.objects(bucket_id,name);
REVOKE ALL ON ALL TABLES IN SCHEMA storage FROM PUBLIC;
GRANT USAGE ON SCHEMA storage TO ` + q(anon) + `, ` + q(authenticated) + `, ` + q(service) + `, ` + q(admin) + `;
GRANT SELECT ON storage.buckets,storage.objects TO ` + q(anon) + `, ` + q(authenticated) + `;
GRANT INSERT,UPDATE,DELETE ON storage.objects TO ` + q(authenticated) + `;
GRANT SELECT,INSERT,UPDATE,DELETE ON storage.buckets,storage.objects TO ` + q(service) + `;
GRANT SELECT,INSERT,UPDATE,DELETE ON storage.buckets,storage.objects TO ` + q(admin) + `;
REVOKE TRIGGER,REFERENCES,TRUNCATE ON storage.buckets,storage.objects FROM ` + q(admin) + `;
ALTER TABLE storage.buckets ENABLE ROW LEVEL SECURITY;
ALTER TABLE storage.objects ENABLE ROW LEVEL SECURITY;
CREATE OR REPLACE FUNCTION auth.uid() RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, auth
AS $$ SELECT CASE WHEN current_setting('request.jwt.claims', true) ~ '"sub"\s*:\s*"[0-9a-fA-F-]{36}"' THEN
  (current_setting('request.jwt.claims', true)::jsonb ->> 'sub')::uuid ELSE NULL END $$;
REVOKE ALL ON FUNCTION auth.uid() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION auth.uid() TO ` + q(anon) + `, ` + q(authenticated) + `, ` + q(service) + `, ` + q(admin) + `;
DROP POLICY IF EXISTS storage_bucket_read ON storage.buckets;
CREATE POLICY storage_bucket_read ON storage.buckets FOR SELECT TO ` + q(anon) + `, ` + q(authenticated) + ` USING (public OR owner_id = auth.uid());
DROP POLICY IF EXISTS storage_bucket_service ON storage.buckets;
CREATE POLICY storage_bucket_service ON storage.buckets FOR ALL TO ` + q(service) + ` USING (true) WITH CHECK (true);
DROP POLICY IF EXISTS storage_object_read ON storage.objects;
CREATE POLICY storage_object_read ON storage.objects FOR SELECT TO ` + q(anon) + `, ` + q(authenticated) + ` USING (EXISTS (SELECT 1 FROM storage.buckets b WHERE b.id = bucket_id AND (b.public OR b.owner_id = auth.uid())) OR owner_id = auth.uid());
DROP POLICY IF EXISTS storage_object_owner ON storage.objects;
CREATE POLICY storage_object_owner ON storage.objects FOR ALL TO ` + q(authenticated) + ` USING (owner_id = auth.uid()) WITH CHECK (owner_id = auth.uid());
DROP POLICY IF EXISTS storage_object_service ON storage.objects;
CREATE POLICY storage_object_service ON storage.objects FOR ALL TO ` + q(service) + ` USING (true) WITH CHECK (true);

CREATE SCHEMA IF NOT EXISTS realtime;
ALTER SCHEMA realtime OWNER TO CURRENT_USER;
REVOKE ALL ON SCHEMA realtime FROM PUBLIC;
CREATE OR REPLACE FUNCTION realtime.notify_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog
AS $$
DECLARE change_id text;
BEGIN
  change_id := COALESCE(to_jsonb(NEW)->>'id', to_jsonb(OLD)->>'id');
  IF change_id IS NOT NULL THEN
    PERFORM pg_notify('pibase_changes', json_build_object('table',TG_TABLE_NAME,'op',TG_OP,'id',change_id)::text);
  END IF;
  RETURN COALESCE(NEW, OLD);
END $$;
CREATE OR REPLACE FUNCTION realtime.enable_table(target regclass) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog
AS $$
DECLARE target_schema text; target_table text;
BEGIN
  SELECT n.nspname,c.relname INTO target_schema,target_table
  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.oid=target;
  IF target_schema <> 'public' OR target_table IS NULL THEN
    RAISE EXCEPTION 'only public tables can be enabled for realtime';
  END IF;
  EXECUTE format('DROP TRIGGER IF EXISTS pibase_realtime_change ON %I.%I',target_schema,target_table);
  EXECUTE format('CREATE TRIGGER pibase_realtime_change AFTER INSERT OR UPDATE OR DELETE ON %I.%I FOR EACH ROW EXECUTE FUNCTION realtime.notify_change()',target_schema,target_table);
END $$;
REVOKE ALL ON FUNCTION realtime.notify_change(), realtime.enable_table(regclass) FROM PUBLIC;
GRANT USAGE ON SCHEMA realtime TO ` + q(admin) + `;
GRANT EXECUTE ON FUNCTION realtime.enable_table(regclass) TO ` + q(admin) + `;

CREATE SCHEMA IF NOT EXISTS cron;
ALTER SCHEMA cron OWNER TO CURRENT_USER;
REVOKE ALL ON SCHEMA cron FROM PUBLIC;
CREATE TABLE IF NOT EXISTS cron.jobs (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  schedule text NOT NULL,
  sql text,
  webhook_url text,
  webhook_method text NOT NULL DEFAULT 'POST',
  webhook_headers jsonb NOT NULL DEFAULT '{}'::jsonb,
  webhook_body bytea NOT NULL DEFAULT ''::bytea,
  enabled boolean NOT NULL DEFAULT true,
  next_run_at timestamptz NOT NULL DEFAULT now(),
  last_run_at timestamptz,
  last_error text,
  CHECK ((sql IS NOT NULL) <> (webhook_url IS NOT NULL)),
  CHECK (webhook_method IN ('POST','PUT','PATCH','DELETE')),
  CHECK (octet_length(webhook_body) <= 1048576)
);
CREATE TABLE IF NOT EXISTS cron.webhook_outbox (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  url text NOT NULL,
  method text NOT NULL DEFAULT 'POST' CHECK (method IN ('POST','PUT','PATCH','DELETE')),
  headers jsonb NOT NULL DEFAULT '{}'::jsonb,
  body bytea NOT NULL DEFAULT ''::bytea CHECK (octet_length(body) <= 1048576),
  attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  leased_until timestamptz,
  delivered_at timestamptz,
  dead_lettered_at timestamptz,
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS webhook_outbox_ready_idx ON cron.webhook_outbox(next_attempt_at) WHERE delivered_at IS NULL AND dead_lettered_at IS NULL;
CREATE INDEX IF NOT EXISTS webhook_outbox_pending_idx ON cron.webhook_outbox(id) WHERE delivered_at IS NULL AND dead_lettered_at IS NULL;
CREATE OR REPLACE FUNCTION cron.enforce_outbox_limit() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cron
AS $$
BEGIN
  PERFORM pg_advisory_xact_lock(hashtext('pibase:cron.webhook_outbox'));
  IF (SELECT count(*) FROM cron.webhook_outbox WHERE delivered_at IS NULL AND dead_lettered_at IS NULL) >= 256 THEN
    RAISE EXCEPTION 'cron webhook outbox pending limit (256) reached';
  END IF;
  RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS cron_webhook_outbox_limit ON cron.webhook_outbox;
CREATE TRIGGER cron_webhook_outbox_limit BEFORE INSERT ON cron.webhook_outbox
FOR EACH ROW EXECUTE FUNCTION cron.enforce_outbox_limit();
CREATE OR REPLACE FUNCTION cron.enqueue_webhook() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cron
AS $$
DECLARE target_url text := TG_ARGV[0]; target_method text := COALESCE(NULLIF(TG_ARGV[1], ''), 'POST');
BEGIN
  IF target_url IS NULL OR target_url = '' THEN
    RAISE EXCEPTION 'cron.enqueue_webhook requires a URL trigger argument';
  END IF;
  IF target_method NOT IN ('POST','PUT','PATCH','DELETE') THEN
    RAISE EXCEPTION 'cron.enqueue_webhook method must be POST, PUT, PATCH, or DELETE';
  END IF;
  INSERT INTO cron.webhook_outbox(url,method,body)
  VALUES (target_url, target_method,
    convert_to(json_build_object(
      'schema', TG_TABLE_SCHEMA, 'table', TG_TABLE_NAME, 'type', TG_OP,
      'record', CASE WHEN TG_OP = 'DELETE' THEN to_jsonb(OLD) ELSE to_jsonb(NEW) END
    )::text, 'UTF8'));
  RETURN COALESCE(NEW, OLD);
END $$;
REVOKE ALL ON ALL TABLES IN SCHEMA cron FROM PUBLIC;
REVOKE ALL ON FUNCTION cron.enforce_outbox_limit(), cron.enqueue_webhook() FROM PUBLIC;
GRANT USAGE ON SCHEMA cron TO ` + q(admin) + `;
GRANT SELECT,INSERT,UPDATE,DELETE ON cron.jobs,cron.webhook_outbox TO ` + q(admin) + `;
REVOKE TRIGGER,REFERENCES,TRUNCATE ON cron.jobs,cron.webhook_outbox FROM ` + q(admin) + `;
GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA cron TO ` + q(admin) + `;
GRANT EXECUTE ON FUNCTION cron.enqueue_webhook() TO ` + q(admin) + `;
` + mfaUpgradeSQL + sessionUpgradeSQL + signInAuditUpgradeSQL + compatibilitySQL(admin, anon, authenticated, service) + authAdminHelpersSQL(admin) + `

ALTER SCHEMA auth OWNER TO CURRENT_USER;
ALTER SCHEMA storage OWNER TO CURRENT_USER;
ALTER SCHEMA realtime OWNER TO CURRENT_USER;
ALTER SCHEMA cron OWNER TO CURRENT_USER;
GRANT USAGE ON SCHEMA auth,storage TO ` + q(anon) + `, ` + q(authenticated) + `, ` + q(service) + `, ` + q(admin) + `;
GRANT SELECT,INSERT ON auth.sign_in_events TO ` + q(admin) + `;
GRANT USAGE ON SCHEMA realtime,cron TO ` + q(admin) + `;
ALTER DEFAULT PRIVILEGES FOR ROLE ` + q(admin) + ` IN SCHEMA public
GRANT SELECT,INSERT,UPDATE,DELETE ON TABLES TO ` + q(anon) + `, ` + q(authenticated) + `, ` + q(service) + `;
ALTER DEFAULT PRIVILEGES FOR ROLE ` + q(admin) + ` IN SCHEMA public
GRANT USAGE,SELECT ON SEQUENCES TO ` + q(anon) + `, ` + q(authenticated) + `, ` + q(service) + `;
`
}

// revokeStrayCreateGrants revokes CREATE on managed schemas from every
// non-operator grantee found in the schema ACL, not only from named roles.
func revokeStrayCreateGrants(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `
SELECT DISTINCT namespace.nspname, grantee_role.rolname
FROM pg_namespace namespace
CROSS JOIN LATERAL aclexplode(COALESCE(namespace.nspacl, acldefault('n', namespace.nspowner))) privilege
LEFT JOIN pg_roles grantee_role ON grantee_role.oid = privilege.grantee
WHERE namespace.nspname = ANY($1::text[])
  AND privilege.privilege_type = 'CREATE'
  AND privilege.grantee <> (SELECT oid FROM pg_roles WHERE rolname = current_user)`, managedSchemas)
	if err != nil {
		return fmt.Errorf("inspect managed schema CREATE grants: %w", err)
	}
	defer rows.Close()
	type grant struct{ schema, role string }
	var stray []grant
	for rows.Next() {
		var schema string
		var role *string
		if err := rows.Scan(&schema, &role); err != nil {
			return err
		}
		if role == nil {
			stray = append(stray, grant{schema, "PUBLIC"})
		} else {
			stray = append(stray, grant{schema, *role})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, g := range stray {
		target := "PUBLIC"
		if g.role != "PUBLIC" {
			target = pgx.Identifier{g.role}.Sanitize()
		}
		if _, err := tx.Exec(ctx, "REVOKE CREATE ON SCHEMA "+pgx.Identifier{g.schema}.Sanitize()+" FROM "+target); err != nil {
			return fmt.Errorf("revoke CREATE on %s from %s: %w", g.schema, g.role, err)
		}
	}
	return nil
}

// customerManagedObjects returns objects not owned by the operator inside a
// managed schema. Before M6c the admin could grant CREATE to another project
// role as well as create objects directly. Moving any such object would
// silently claim customer state, so the migration fails closed and names it.
func customerManagedObjects(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `
SELECT identified.type,identified.identity
FROM pg_shdepend dependency
CROSS JOIN LATERAL pg_identify_object(
  dependency.classid,dependency.objid,dependency.objsubid
) AS identified
WHERE dependency.refclassid='pg_authid'::regclass
  AND dependency.dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
  AND dependency.refobjid<>(SELECT oid FROM pg_roles WHERE rolname=current_user)
  AND dependency.deptype='o'
  AND identified.schema=ANY($1::text[])
ORDER BY identified.schema,identified.type,identified.identity`, managedSchemas)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects []string
	for rows.Next() {
		var objectType, identity string
		if err := rows.Scan(&objectType, &identity); err != nil {
			return nil, err
		}
		objects = append(objects, fmt.Sprintf("%s %s", objectType, identity))
	}
	return objects, rows.Err()
}

func ensureNoCustomerManagedObjects(ctx context.Context, tx pgx.Tx) error {
	objects, err := customerManagedObjects(ctx, tx)
	if err != nil {
		return fmt.Errorf("inspect managed schemas for customer objects: %w", err)
	}
	if len(objects) != 0 {
		return fmt.Errorf("customer-owned objects in managed schemas: %s", strings.Join(objects, ", "))
	}
	return nil
}

// compatibilitySQL adds Supabase's auth.jwt()/auth.role() and storage path
// helpers, a write hook that lets a project narrow uploads with its own
// migration, and row access for the project admin so migrations can create and
// update buckets.
//
// The default storage_object_owner policy lets any signed-in user write objects
// they own. Policies on storage.objects belong to the operator, and permissive
// policies can only widen access, so a project cannot narrow that rule itself.
// Instead, when the project defines
//
//	public.storage_write_allowed(bucket_id text, name text) RETURNS boolean
//
// every signed-in insert, update and delete must also satisfy it. The hook runs
// with the caller's rights; a missing function allows the write, and a NULL
// result or an error refuses it. The service role is not affected.
func compatibilitySQL(admin, anon, authenticated, service string) string {
	q := func(role string) string { return pgx.Identifier{role}.Sanitize() }
	everyone := q(anon) + ", " + q(authenticated) + ", " + q(service) + ", " + q(admin)
	return `
CREATE OR REPLACE FUNCTION auth.jwt() RETURNS jsonb
LANGUAGE sql STABLE SET search_path = pg_catalog
AS $$ SELECT coalesce(nullif(current_setting('request.jwt.claims', true), ''), '{}')::jsonb $$;
CREATE OR REPLACE FUNCTION auth.role() RETURNS text
LANGUAGE sql STABLE SET search_path = pg_catalog
AS $$ SELECT auth.jwt() ->> 'role' $$;
REVOKE ALL ON FUNCTION auth.jwt(), auth.role() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION auth.jwt(), auth.role() TO ` + everyone + `;
CREATE OR REPLACE FUNCTION storage.foldername(name text) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog
AS $$ SELECT (string_to_array(name, '/'))[1:greatest(coalesce(array_length(string_to_array(name, '/'), 1), 0) - 1, 0)] $$;
CREATE OR REPLACE FUNCTION storage.filename(name text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog
AS $$ SELECT (string_to_array(name, '/'))[array_length(string_to_array(name, '/'), 1)] $$;
CREATE OR REPLACE FUNCTION storage.extension(name text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog
AS $$ SELECT reverse(split_part(reverse(storage.filename(name)), '.', 1)) $$;
CREATE OR REPLACE FUNCTION storage.write_allowed(bucket text, object_name text) RETURNS boolean
LANGUAGE plpgsql STABLE SET search_path = pg_catalog
AS $$
DECLARE allowed boolean;
BEGIN
  IF to_regprocedure('public.storage_write_allowed(text,text)') IS NULL THEN
    RETURN true;
  END IF;
  EXECUTE 'SELECT public.storage_write_allowed($1, $2)' INTO allowed USING bucket, object_name;
  RETURN coalesce(allowed, false);
END $$;
REVOKE ALL ON FUNCTION storage.foldername(text), storage.filename(text), storage.extension(text), storage.write_allowed(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION storage.foldername(text), storage.filename(text), storage.extension(text), storage.write_allowed(text, text) TO ` + everyone + `;
DROP POLICY IF EXISTS storage_object_write_hook_insert ON storage.objects;
CREATE POLICY storage_object_write_hook_insert ON storage.objects AS RESTRICTIVE FOR INSERT TO ` + q(authenticated) + `
  WITH CHECK (storage.write_allowed(bucket_id, name));
DROP POLICY IF EXISTS storage_object_write_hook_update ON storage.objects;
CREATE POLICY storage_object_write_hook_update ON storage.objects AS RESTRICTIVE FOR UPDATE TO ` + q(authenticated) + `
  USING (storage.write_allowed(bucket_id, name)) WITH CHECK (storage.write_allowed(bucket_id, name));
DROP POLICY IF EXISTS storage_object_write_hook_delete ON storage.objects;
CREATE POLICY storage_object_write_hook_delete ON storage.objects AS RESTRICTIVE FOR DELETE TO ` + q(authenticated) + `
  USING (storage.write_allowed(bucket_id, name));
-- Migrations may create and change buckets. Deleting one goes through the
-- storage API so its files are removed too, and object rows stay read-only
-- here because they must match the files on disk.
DROP POLICY IF EXISTS storage_bucket_admin_read ON storage.buckets;
CREATE POLICY storage_bucket_admin_read ON storage.buckets FOR SELECT TO ` + q(admin) + ` USING (true);
DROP POLICY IF EXISTS storage_bucket_admin_insert ON storage.buckets;
CREATE POLICY storage_bucket_admin_insert ON storage.buckets FOR INSERT TO ` + q(admin) + ` WITH CHECK (true);
DROP POLICY IF EXISTS storage_bucket_admin_update ON storage.buckets;
CREATE POLICY storage_bucket_admin_update ON storage.buckets FOR UPDATE TO ` + q(admin) + ` USING (true) WITH CHECK (true);
DROP POLICY IF EXISTS storage_object_admin_read ON storage.objects;
CREATE POLICY storage_object_admin_read ON storage.objects FOR SELECT TO ` + q(admin) + ` USING (true);
`
}

// CurrentProjectSchemaVersion is the managed schema version this build creates.
func CurrentProjectSchemaVersion() int { return currentProjectSchemaVersion }
