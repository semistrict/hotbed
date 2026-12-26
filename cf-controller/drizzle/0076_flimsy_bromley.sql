ALTER TABLE `sessions` ADD `priority` integer DEFAULT 0 NOT NULL;--> statement-breakpoint
ALTER TABLE `sessions` ADD `priority_approval` text DEFAULT '' NOT NULL;