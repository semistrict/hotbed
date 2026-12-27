CREATE TABLE `d7_events` (
	`id` integer PRIMARY KEY AUTOINCREMENT NOT NULL,
	`event_key` text NOT NULL,
	`subject` text NOT NULL,
	`thread` text NOT NULL,
	`link` text NOT NULL,
	`org` text NOT NULL,
	`spec` text NOT NULL,
	`status` text NOT NULL,
	`receipt` text DEFAULT '' NOT NULL,
	`invalid` integer DEFAULT 0 NOT NULL,
	`attempts` integer DEFAULT 0 NOT NULL,
	`reason` text DEFAULT '' NOT NULL,
	`due` integer
);
--> statement-breakpoint
CREATE UNIQUE INDEX `d7_event_target` ON `d7_events` (`event_key`,`thread`);--> statement-breakpoint
CREATE INDEX `d7_event_due` ON `d7_events` (`due`,`id`);--> statement-breakpoint
CREATE INDEX `d7_event_subject` ON `d7_events` (`subject`,`thread`) WHERE due IS NOT NULL;--> statement-breakpoint
CREATE INDEX `d7_event_fifo` ON `d7_events` (`thread`,`id`) WHERE due IS NOT NULL AND receipt = '';--> statement-breakpoint
CREATE INDEX `d7_event_state` ON `d7_events` (`link`,`status`,`id`);