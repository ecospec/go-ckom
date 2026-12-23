SELECT `probe_id`, ? AS `metric`
FROM ?
WHERE `status` = ? AND `recorded_at` >= ?
ORDER BY `recorded_at` DESC
LIMIT ?
