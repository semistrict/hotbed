CREATE TABLE `ci_github_webhooks` (
	`id` text PRIMARY KEY NOT NULL,
	`project` text NOT NULL,
	`repo` text DEFAULT '' NOT NULL,
	`github_repo` text NOT NULL,
	`github_host` text DEFAULT 'github.com' NOT NULL,
	`secret` text NOT NULL,
	`report_mode` text DEFAULT 'auto' NOT NULL,
	`app_id` text DEFAULT '' NOT NULL,
	`app_installation_id` text DEFAULT '' NOT NULL,
	`app_private_key_pem` text DEFAULT '' NOT NULL,
	`allow_fork_prs` integer DEFAULT 0 NOT NULL,
	`github_hook_id` text DEFAULT '' NOT NULL,
	`active` integer DEFAULT 1 NOT NULL,
	`last_delivery_at` integer DEFAULT 0 NOT NULL,
	`last_delivery_id` text DEFAULT '' NOT NULL,
	`last_event` text DEFAULT '' NOT NULL,
	`last_error` text DEFAULT '' NOT NULL,
	`created_at` integer NOT NULL,
	`updated_at` integer NOT NULL
);
--> statement-breakpoint
CREATE INDEX `ci_github_webhooks_project` ON `ci_github_webhooks` (`project`);--> statement-breakpoint
CREATE INDEX `ci_github_webhooks_repo` ON `ci_github_webhooks` (`github_repo`);--> statement-breakpoint
ALTER TABLE `ci_jobs` ADD `github_check_run_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
CREATE INDEX `ci_jobs_github_check_run` ON `ci_jobs` (`github_check_run_id`) WHERE "ci_jobs"."github_check_run_id" != '';--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `webhook_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `github_repo` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `github_pr_number` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `ci_runs` ADD `github_delivery_id` text DEFAULT '' NOT NULL;--> statement-breakpoint
CREATE INDEX `ci_runs_github_delivery` ON `ci_runs` (`github_delivery_id`) WHERE "ci_runs"."github_delivery_id" != '';