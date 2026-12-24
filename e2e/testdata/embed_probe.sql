SELECT id, ? AS metric
FROM ?
WHERE status = ? AND created >= ?
ORDER BY id ASC
LIMIT ?
