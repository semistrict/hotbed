DROP INDEX `benchmarks_branch`;--> statement-breakpoint
DROP INDEX `benchmarks_host`;--> statement-breakpoint
CREATE INDEX `benchmarks_slug` ON `benchmarks` (`slug`,`recorded_at`,`id`);--> statement-breakpoint
CREATE INDEX `benchmarks_baseline` ON `benchmarks` (`baseline_id`) WHERE "benchmarks"."baseline_id" IS NOT NULL;--> statement-breakpoint
CREATE INDEX `benchmarks_branch` ON `benchmarks` (`project_id`,`git_branch`,`recorded_at`,`id`) WHERE "benchmarks"."git_branch" != '';--> statement-breakpoint
CREATE INDEX `benchmarks_host` ON `benchmarks` (`project_id`,`env_host`,`recorded_at`,`id`) WHERE "benchmarks"."env_host" != '';