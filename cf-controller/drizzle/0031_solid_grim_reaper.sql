ALTER TABLE `nodes` ADD `draining` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `nodes` ADD `drain_reason` text DEFAULT '' NOT NULL;