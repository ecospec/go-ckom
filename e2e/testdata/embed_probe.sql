SELECT id, ? AS metric
FROM ?
WHERE status = ? AND ts >= ?
ORDER BY id ASC
LIMIT ?
