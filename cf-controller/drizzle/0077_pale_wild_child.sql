ALTER TABLE `ci_runs` ADD `requested_session_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `sessions` ADD `parent_session_id` text DEFAULT '' NOT NULL;