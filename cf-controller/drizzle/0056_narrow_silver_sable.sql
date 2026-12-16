CREATE TABLE `ci_status_reports` (
	`scope` text PRIMARY KEY NOT NULL,
	`run_id` text NOT NULL,
	`created_at` integer NOT NULL,
	`due_at` integer NOT NULL,
	`sent` text DEFAULT '[]' NOT NULL,
	`failures` integer DEFAULT 0 NOT NULL,
	FOREIGN KEY (`run_id`) REFERENCES `ci_runs`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `ci_status_reports_run` ON `ci_status_reports` (`run_id`);--> statement-breakpoint
CREATE INDEX `ci_status_reports_due` ON `ci_status_reports` (`due_at`) WHERE "ci_status_reports"."due_at" > 0;