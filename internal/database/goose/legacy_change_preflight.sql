-- Run on schema 42 before upgrading. No rows means neither legacy melt
-- change guard is blocked; other migration checks still apply.
SELECT c.quote, q.state AS melt_state, count(*) AS change_outputs,
       CASE WHEN q.quote IS NULL THEN 'orphan_change'
            WHEN q.state IS DISTINCT FROM 'PENDING' THEN 'nonpending_change'
            ELSE 'pending_multiple_outputs'
       END AS category
FROM melt_change_message c
LEFT JOIN melt_request q ON q.quote = c.quote
GROUP BY c.quote, q.quote, q.state
HAVING q.state IS DISTINCT FROM 'PENDING' OR count(*) > 1
ORDER BY c.quote;
