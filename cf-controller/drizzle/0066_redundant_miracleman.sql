CREATE TABLE `benchmarks` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`project_id` integer NOT NULL,
	`slug` text NOT NULL,
	`kind` text NOT NULL,
	`title` text NOT NULL,
	`recorded_at` integer NOT NULL,
	`updated_at` integer NOT NULL,
	`session_id` text DEFAULT '' NOT NULL,
	`git_repo` text DEFAULT '' NOT NULL,
	`git_branch` text DEFAULT '' NOT NULL,
	`git_commit` text DEFAULT '' NOT NULL,
	`env_host` text DEFAULT '' NOT NULL,
	`isolated_bench` integer DEFAULT 0 NOT NULL,
	`baseline_id` integer,
	`tags_json` text DEFAULT '[]' NOT NULL,
	`suites_json` text DEFAULT '[]' NOT NULL,
	`search_text` text DEFAULT '' NOT NULL,
	`summary_doc` text NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`project_id`) REFERENCES `projects`(`id`) ON UPDATE no action ON DELETE no action
);
--> statement-breakpoint
CREATE UNIQUE INDEX `benchmarks_project_slug` ON `benchmarks` (`project_id`,`slug`);--> statement-breakpoint
CREATE INDEX `benchmarks_project_recorded` ON `benchmarks` (`project_id`,`recorded_at`,`id`);--> statement-breakpoint
CREATE INDEX `benchmarks_recorded` ON `benchmarks` (`recorded_at`,`id`);--> statement-breakpoint
CREATE INDEX `benchmarks_session` ON `benchmarks` (`session_id`,`recorded_at`);--> statement-breakpoint
CREATE INDEX `benchmarks_commit` ON `benchmarks` (`project_id`,`git_commit`) WHERE "benchmarks"."git_commit" != '';--> statement-breakpoint
CREATE INDEX `benchmarks_branch` ON `benchmarks` (`project_id`,`git_branch`) WHERE "benchmarks"."git_branch" != '';--> statement-breakpoint
CREATE INDEX `benchmarks_host` ON `benchmarks` (`project_id`,`env_host`) WHERE "benchmarks"."env_host" != '';