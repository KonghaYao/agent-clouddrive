-- Personal organization provisioning for the Logto BFF.
--
-- The unique (issuer, subject) mapping is authoritative. The deterministic
-- organization name lets a retry recover an organization created before this
-- row was committed. No e-mail, display name or token is stored here.
ALTER TABLE bff_sessions ADD COLUMN organization_id text
    CHECK (organization_id IS NULL OR (organization_id <> '' AND length(organization_id) <= 256));

CREATE TABLE bff_personal_organizations (
    issuer text NOT NULL CHECK (issuer <> '' AND length(issuer) <= 512),
    subject text NOT NULL CHECK (subject <> '' AND length(subject) <= 256),
    organization_id text NOT NULL CHECK (organization_id <> '' AND length(organization_id) <= 256),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (issuer, subject),
    UNIQUE (organization_id)
);
