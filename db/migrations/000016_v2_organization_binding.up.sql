-- Bind v2 drives to Logto organizations.
--
-- A v2 API token carries exactly one organization_id. All principals created
-- from such a token represent the drive (organization), not the individual
-- browser user, so every member of the organization resolves to the same local
-- principal and therefore the same space. v1 principals keep organization_id
-- empty and are unaffected.
ALTER TABLE principals ADD COLUMN organization_id text NOT NULL DEFAULT ''
    CHECK (organization_id = '' OR (length(organization_id) <= 256 AND organization_id !~ '[[:cntrl:]]'));

CREATE UNIQUE INDEX principals_organization_unique
    ON principals (issuer, organization_id) WHERE organization_id <> '';

ALTER TABLE spaces ADD COLUMN organization_id text NOT NULL DEFAULT ''
    CHECK (organization_id = '' OR (length(organization_id) <= 256 AND organization_id !~ '[[:cntrl:]]'));

-- Organization ids are global in one Logto deployment; the local mapping must
-- also be global so two issuers can never claim the same drive.
CREATE UNIQUE INDEX spaces_organization_unique
    ON spaces (organization_id) WHERE organization_id <> '';
