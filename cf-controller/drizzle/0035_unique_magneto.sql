CREATE TABLE `ci_workflows` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text NOT NULL,
	`name` text NOT NULL,
	`repo` text DEFAULT '' NOT NULL,
	`workflow_name` text NOT NULL,
	`workflow_file` text DEFAULT '' NOT NULL,
	`workflow_yaml` text NOT NULL,
	`default_ref` text DEFAULT 'refs/heads/main' NOT NULL,
	`push_branches_json` text DEFAULT '[]' NOT NULL,
	`push_tags_json` text DEFAULT '[]' NOT NULL,
	`pull_request` integer DEFAULT 0 NOT NULL,
	`crons_json` text DEFAULT '[]' NOT NULL,
	`workflow_dispatch` integer DEFAULT 1 NOT NULL,
	`paused` integer DEFAULT 0 NOT NULL,
	`keep_on_fail` integer DEFAULT 1 NOT NULL,
	`job_count` integer DEFAULT 0 NOT NULL,
	`matrix_job_count` integer DEFAULT 0 NOT NULL,
	`job_keys_json` text DEFAULT '[]' NOT NULL,
	`next_at` integer DEFAULT 0 NOT NULL,
	`last_run_id` text DEFAULT '' NOT NULL,
	`last_run_at` integer DEFAULT 0 NOT NULL,
	`created_at` integer NOT NULL,
	`updated_at` integer NOT NULL
);
--> statement-breakpoint
CREATE UNIQUE INDEX `ci_workflows_project_name` ON `ci_workflows` (`project`,`name`);--> statement-breakpoint
CREATE INDEX `ci_workflows_next` ON `ci_workflows` (`paused`,`next_at`);