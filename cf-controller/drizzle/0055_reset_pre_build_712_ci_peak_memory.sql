-- Clear pre-build-712 page-cache-inflated peakMemoryBytes on CI history rows
-- (build 712 deployed 2026-12-14T22:20:00Z = 1797286800000 ms) so deadlocked
-- and starved CI jobs immediately recover using real anon working-set peaks
-- (board #17444).
UPDATE `history`
SET `doc` = json_remove(`doc`, '$.peakMemoryBytes')
WHERE `id` LIKE 'ci-%'
  AND `ended_at` >= 1700000000000
  AND `ended_at` < 1797286800000
  AND json_extract(`doc`, '$.peakMemoryBytes') IS NOT NULL;
