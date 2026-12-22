"""The audit log is append-only in the database too: UPDATE, DELETE and
TRUNCATE are refused by triggers (PostgreSQL). On SQLite (tests without
Postgres) the model guard alone applies."""

from django.db import migrations

UP = """
CREATE OR REPLACE FUNCTION accounts_auditlog_immutable() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit log is append-only (%%)', TG_OP USING ERRCODE = 'insufficient_privilege';
END $$ LANGUAGE plpgsql;
CREATE TRIGGER accounts_auditlog_no_update BEFORE UPDATE OR DELETE ON accounts_auditlog
  FOR EACH ROW EXECUTE FUNCTION accounts_auditlog_immutable();
CREATE TRIGGER accounts_auditlog_no_truncate BEFORE TRUNCATE ON accounts_auditlog
  FOR EACH STATEMENT EXECUTE FUNCTION accounts_auditlog_immutable();
ALTER TABLE accounts_staffprofile ADD CONSTRAINT accounts_staffprofile_role_valid
  CHECK (role IN ('superadmin','finance','operations','support','viewer'));
"""

DOWN = """
ALTER TABLE accounts_staffprofile DROP CONSTRAINT IF EXISTS accounts_staffprofile_role_valid;
DROP TRIGGER IF EXISTS accounts_auditlog_no_truncate ON accounts_auditlog;
DROP TRIGGER IF EXISTS accounts_auditlog_no_update ON accounts_auditlog;
DROP FUNCTION IF EXISTS accounts_auditlog_immutable();
"""


def up(apps, schema_editor):
    if schema_editor.connection.vendor == "postgresql":
        schema_editor.execute(UP)


def down(apps, schema_editor):
    if schema_editor.connection.vendor == "postgresql":
        schema_editor.execute(DOWN)


class Migration(migrations.Migration):
    dependencies = [("accounts", "0001_initial")]
    operations = [migrations.RunPython(up, down)]
