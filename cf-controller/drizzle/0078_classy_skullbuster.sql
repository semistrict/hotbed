CREATE TABLE `d7_bindings` (
	`thread` text PRIMARY KEY NOT NULL,
	`link` text NOT NULL,
	`environment` text NOT NULL
);
--> statement-breakpoint
CREATE TABLE `d7_deliveries` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`batch_id` integer NOT NULL,
	`thread` text NOT NULL,
	`destination` text DEFAULT '' NOT NULL,
	`environment` text NOT NULL,
	`link` text NOT NULL,
	`org` text NOT NULL,
	`message` text NOT NULL,
	`status` text NOT NULL,
	`receipt` text DEFAULT '' NOT NULL,
	`reason` text DEFAULT '' NOT NULL,
	`attempts` integer DEFAULT 0 NOT NULL,
	`due` integer
);
--> statement-breakpoint
CREATE UNIQUE INDEX `d7_batch_thread` ON `d7_deliveries` (`batch_id`,`thread`);--> statement-breakpoint
CREATE INDEX `d7_due` ON `d7_deliveries` (`due`,`id`);--> statement-breakpoint
CREATE INDEX `d7_fifo` ON `d7_deliveries` (`thread`,`id`) WHERE due IS NOT NULL;--> statement-breakpoint
CREATE INDEX `d7_status` ON `d7_deliveries` (`status`,`id`);--> statement-breakpoint
CREATE TABLE `review_submissions` (
	`key` text PRIMARY KEY NOT NULL,
	`request` text NOT NULL,
	`response` text NOT NULL
);
