-- Bouncer gives apps no email addresses: an API token records its owner's login.
ALTER TABLE `api_tokens` RENAME COLUMN `email` TO `login`;--> statement-breakpoint
-- The WorkOS-era CLI device and handoff records, and the sign-up code seed marker.
DELETE FROM `kv_meta` WHERE `key` LIKE 'cli\_%' ESCAPE '\' OR `key` = 'signup_codes_seeded';
