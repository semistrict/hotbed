CREATE TABLE `gc_cell_usage` (
	`cell` text PRIMARY KEY NOT NULL,
	`tenant` text NOT NULL,
	`measured_unix_ms` integer,
	`objects` integer,
	`bytes` integer,
	`kinds_json` text,
	`updated_at` integer NOT NULL
);
