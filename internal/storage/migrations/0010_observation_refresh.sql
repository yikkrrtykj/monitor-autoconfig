-- B1-R03: low-write refresh of an unchanged observation. The live view
-- keeps four separate times of a device's latest accepted observation:
--   observed_at           the latest fully persisted observation (its row in
--                         device_observations is observation_seq);
--   last_success_at       the latest successful collection, full or refresh;
--   content_changed_at    when the observed content (everything but the
--                         observation time) last changed;
--   identity_confirmed_at the latest observation that confirmed stable
--                         identity (strong attach or creation; a provisional
--                         refresh or a low-write refresh never moves it).
-- content_fingerprint identifies the content (intake fingerprint without
-- observed_at, plus quality); refresh_count counts refreshes since the last
-- full observation. Existing rows take their full observation time.
ALTER TABLE device_live_view ADD COLUMN last_success_at TEXT;
ALTER TABLE device_live_view ADD COLUMN content_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE device_live_view ADD COLUMN content_changed_at TEXT;
ALTER TABLE device_live_view ADD COLUMN identity_confirmed_at TEXT;
ALTER TABLE device_live_view ADD COLUMN refresh_count INTEGER NOT NULL DEFAULT 0 CHECK (refresh_count >= 0);
UPDATE device_live_view SET last_success_at = observed_at, content_changed_at = observed_at;
