ALTER TABLE users
    ADD COLUMN oidc_issuer text,
    ADD COLUMN oidc_subject text,
    ADD CONSTRAINT users_oidc_subject_pair CHECK (
        (oidc_issuer IS NULL AND oidc_subject IS NULL)
        OR (identity_type = 'oidc' AND oidc_issuer IS NOT NULL AND oidc_subject IS NOT NULL)
    );

CREATE UNIQUE INDEX users_oidc_member_subject
    ON users (org_id, oidc_issuer, oidc_subject)
    WHERE oidc_issuer IS NOT NULL;
