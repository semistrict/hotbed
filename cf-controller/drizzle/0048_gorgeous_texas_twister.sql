CREATE TABLE `ci_attempts` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`project` text NOT NULL,
	`repo` text NOT NULL,
	`source` text NOT NULL,
	`spec_hash` text NOT NULL,
	`job_id` text NOT NULL,
	`attempt` integer NOT NULL,
	`conclusion` text NOT NULL,
	`reusable` integer NOT NULL,
	`ended_at` integer NOT NULL,
	`duration_ms` integer NOT NULL,
	`command_id` text NOT NULL
);
--> statement-breakpoint
CREATE UNIQUE INDEX `ci_attempts_job` ON `ci_attempts` (`job_id`,`attempt`);--> statement-breakpoint
CREATE INDEX `ci_attempts_source` ON `ci_attempts` (`project`,`repo`,`source`,`spec_hash`,`reusable`,`id`);--> statement-breakpoint
DROP INDEX `ci_jobs_sha_spec`;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `tree_sha` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `fresh` integer DEFAULT 0 NOT NULL;