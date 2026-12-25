CREATE TABLE `session_calls` (
	`id` text PRIMARY KEY NOT NULL,
	`session_id` text NOT NULL,
	`started_at` integer NOT NULL,
	`ended_at` integer,
	`command` text NOT NULL,
	`outcome` integer NOT NULL,
	`error_code` text NOT NULL,
	`build` integer NOT NULL,
	`doc` text NOT NULL
);
--> statement-breakpoint
CREATE INDEX `session_calls_started` ON `session_calls` (`started_at`);--> statement-breakpoint
CREATE INDEX `session_calls_session` ON `session_calls` (`session_id`,`started_at`);