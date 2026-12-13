CREATE TABLE `ci_job_skips` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text NOT NULL,
	`repo` text DEFAULT '' NOT NULL,
	`sha` text DEFAULT '' NOT NULL,
	`tree_sha` text DEFAULT '' NOT NULL,
	`workflow_name` text DEFAULT '' NOT NULL,
	`all_jobs` integer DEFAULT 0 NOT NULL,
	`job_selectors_json` text DEFAULT '[]' NOT NULL,
	`reason` text NOT NULL,
	`actor` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`t3code_thread_id` text DEFAULT '' NOT NULL,
	`created_at` integer NOT NULL
);
--> statement-breakpoint
CREATE INDEX `ci_job_skips_project_sha` ON `ci_job_skips` (`project`,`sha`);--> statement-breakpoint
CREATE INDEX `ci_job_skips_project_tree` ON `ci_job_skips` (`project`,`tree_sha`);--> statement-breakpoint
CREATE INDEX `ci_job_skips_project_created` ON `ci_job_skips` (`project`,`created_at`);--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `skip_reason` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `skipped_by` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `skip_id` text DEFAULT '' NOT NULL;