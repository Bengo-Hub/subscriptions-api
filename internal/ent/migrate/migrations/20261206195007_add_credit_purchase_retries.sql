-- Create "credit_purchase_retries" table
CREATE TABLE "credit_purchase_retries" ("id" uuid NOT NULL, "tenant_id" uuid NOT NULL, "intent_id" uuid NOT NULL, "status" character varying NOT NULL DEFAULT 'retrying', "attempts" bigint NOT NULL DEFAULT 0, "next_attempt_at" timestamptz NULL, "last_error" text NOT NULL DEFAULT '', "alert_attempts" bigint NOT NULL DEFAULT 0, "next_alert_at" timestamptz NULL, "alerted_at" timestamptz NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create index "creditpurchaseretry_status_next_attempt_at" to table: "credit_purchase_retries"
CREATE INDEX "creditpurchaseretry_status_next_attempt_at" ON "credit_purchase_retries" ("status", "next_attempt_at");
-- Create index "creditpurchaseretry_tenant_id_intent_id" to table: "credit_purchase_retries"
CREATE UNIQUE INDEX "creditpurchaseretry_tenant_id_intent_id" ON "credit_purchase_retries" ("tenant_id", "intent_id");
