-- At most one active record may own an access-token key or a refresh-token
-- key for a given user. This makes "one session => one redeemable token pair"
-- a database invariant, so concurrent rotations can never leave a duplicate
-- active record behind.
CREATE UNIQUE INDEX keystore_user_pkey_active_uidx
ON keystore (user_id, p_key)
WHERE status = TRUE;

CREATE UNIQUE INDEX keystore_user_skey_active_uidx
ON keystore (user_id, s_key)
WHERE status = TRUE;
