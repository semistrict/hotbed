CREATE TABLE `ci_blobs` (
	`object_key` text PRIMARY KEY NOT NULL,
	`kind` text NOT NULL,
	`run_id` text NOT NULL,
	`job_id` text DEFAULT '' NOT NULL,
	`name` text DEFAULT '' NOT NULL,
	`bucket` text DEFAULT '' NOT NULL,
	`bytes_raw` integer DEFAULT 0 NOT NULL,
	`bytes_stored` integer DEFAULT 0 NOT NULL,
	`content_type` text DEFAULT 'application/gzip' NOT NULL,
	`created_at` integer NOT NULL,
	`expires_at` integer NOT NULL
);
--> statement-breakpoint
CREATE INDEX `ci_blobs_run` ON `ci_blobs` (`run_id`,`kind`);--> statement-breakpoint
CREATE INDEX `ci_blobs_expiry` ON `ci_blobs` (`expires_at`);--> statement-breakpoint
CREATE TABLE `ci_jobs` (
	`id` text PRIMARY KEY NOT NULL,
	`run_id` text NOT NULL,
	`job_key` text NOT NULL,
	`name` text NOT NULL,
	`attempt` integer DEFAULT 1 NOT NULL,
	`layer` integer DEFAULT 0 NOT NULL,
	`status` text NOT NULL,
	`conclusion` text DEFAULT '' NOT NULL,
	`runs_on` text DEFAULT '' NOT NULL,
	`needs_json` text DEFAULT '[]' NOT NULL,
	`matrix_json` text DEFAULT '{}' NOT NULL,
	`workspace_id` text DEFAULT '' NOT NULL,
	`command_id` text DEFAULT '' NOT NULL,
	`node_id` text DEFAULT '' NOT NULL,
	`outputs_json` text DEFAULT '{}' NOT NULL,
	`steps_json` text DEFAULT '[]' NOT NULL,
	`annotations_json` text DEFAULT '[]' NOT NULL,
	`summary` text DEFAULT '' NOT NULL,
	`log_object_key` text DEFAULT '' NOT NULL,
	`log_bytes_raw` integer DEFAULT 0 NOT NULL,
	`log_expires_at` integer DEFAULT 0 NOT NULL,
	`keep_workspace` integer DEFAULT 0 NOT NULL,
	`overrides_json` text DEFAULT '{}' NOT NULL,
	`started_at` integer DEFAULT 0 NOT NULL,
	`ended_at` integer DEFAULT 0 NOT NULL,
	`duration_ms` integer DEFAULT 0 NOT NULL,
	`error_msg` text DEFAULT '' NOT NULL,
	FOREIGN KEY (`run_id`) REFERENCES `ci_runs`(`id`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE INDEX `ci_jobs_run` ON `ci_jobs` (`run_id`);--> statement-breakpoint
CREATE INDEX `ci_jobs_command` ON `ci_jobs` (`command_id`);--> statement-breakpoint
CREATE INDEX `ci_jobs_status` ON `ci_jobs` (`status`);--> statement-breakpoint
CREATE TABLE `ci_runs` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text NOT NULL,
	`repo` text DEFAULT '' NOT NULL,
	`workflow_name` text NOT NULL,
	`workflow_file` text DEFAULT '' NOT NULL,
	`workflow_yaml` text NOT NULL,
	`ref` text DEFAULT 'refs/heads/main' NOT NULL,
	`sha` text DEFAULT '' NOT NULL,
	`event` text DEFAULT 'workflow_dispatch' NOT NULL,
	`actor` text DEFAULT '' NOT NULL,
	`status` text NOT NULL,
	`conclusion` text DEFAULT '' NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`keep_on_fail` integer DEFAULT 1 NOT NULL,
	`keep_workspace` integer DEFAULT 0 NOT NULL,
	`extra_env_json` text DEFAULT '{}' NOT NULL,
	`started_at` integer DEFAULT 0 NOT NULL,
	`ended_at` integer DEFAULT 0 NOT NULL,
	`duration_ms` integer DEFAULT 0 NOT NULL,
	`created_at` integer NOT NULL
);
--> statement-breakpoint
CREATE INDEX `ci_runs_project_created` ON `ci_runs` (`project`,`created_at`);--> statement-breakpoint
CREATE INDEX `ci_runs_status` ON `ci_runs` (`status`);