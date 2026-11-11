ALTER TABLE bff_sessions ADD COLUMN id_token_enc bytea
    CHECK (id_token_enc IS NULL OR octet_length(id_token_enc) >= 1);
