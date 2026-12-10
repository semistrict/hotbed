ALTER TABLE `ci_jobs` ADD `spec_hash` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `sha` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `reusable` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `reused_from_job_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `reused_from_run_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
CREATE INDEX `ci_jobs_sha_spec` ON `ci_jobs` (`sha`,`spec_hash`,`status`) WHERE "ci_jobs"."sha" != '' AND "ci_jobs"."spec_hash" != '' AND "ci_jobs"."reusable" = 1;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `clean` integer DEFAULT 1 NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `bundle_object_key` text DEFAULT '' NOT NULL;--> statement-breakpoint
CREATE INDEX `ci_runs_project_sha` ON `ci_runs` (`project`,`sha`,`created_at`) WHERE "ci_runs"."sha" != '';