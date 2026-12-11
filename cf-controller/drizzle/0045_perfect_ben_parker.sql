CREATE TABLE `review_walkthroughs` (
	`review_id` integer PRIMARY KEY NOT NULL,
	`updated_at` integer NOT NULL,
	`doc` text NOT NULL,
	FOREIGN KEY (`review_id`) REFERENCES `reviews`(`id`) ON UPDATE no action ON DELETE no action
);
--> statement-breakpoint
ALTER TABLE `review_events` ADD `walkthrough_step` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `review_events` ADD `hunk_id` text DEFAULT '' NOT NULL;