CREATE TABLE `failure_watches` (
	`name` text PRIMARY KEY NOT NULL,
	`schedule` text DEFAULT '' NOT NULL,
	`project` text NOT NULL,
	`workflow` text DEFAULT '' NOT NULL,
	`doc` text NOT NULL
);
--> statement-breakpoint
CREATE TABLE `thread_launches` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`watch` text NOT NULL,
	`run_id` text NOT NULL,
	`host` text NOT NULL,
	`state` integer NOT NULL,
	`claimed_at` integer,
	`doc` text NOT NULL,
	FOREIGN KEY (`watch`) REFERENCES `failure_watches`(`name`) ON UPDATE no action ON DELETE cascade
);
--> statement-breakpoint
CREATE UNIQUE INDEX `thread_launches_run` ON `thread_launches` (`watch`,`run_id`);--> statement-breakpoint
CREATE INDEX `thread_launches_watch` ON `thread_launches` (`watch`,`id`);--> statement-breakpoint
CREATE INDEX `thread_launches_open` ON `thread_launches` (`host`,`state`,`id`) WHERE "thread_launches"."state" IN (1, 2);