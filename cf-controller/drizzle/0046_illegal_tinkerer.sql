ALTER TABLE `review_events` ADD `path` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `review_events` ADD `line_side` text DEFAULT '' NOT NULL;--> statement-breakpoint
ALTER TABLE `review_events` ADD `start_line` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `review_events` ADD `end_line` integer DEFAULT 0 NOT NULL;