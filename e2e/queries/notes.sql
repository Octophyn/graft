-- Notes whose title matches a pattern, or with one of the given ids.
-- name: SearchNotes :many
-- graft: readonly
SELECT id, title, body, created_at FROM notes
WHERE title LIKE :pattern OR id IN (:ids)
ORDER BY id
LIMIT :limit;

-- The titles of the first notes.
-- name: NoteTitles :many
-- graft: readonly
SELECT title FROM notes ORDER BY id LIMIT :limit;

-- How many notes the caller's tenant has.
-- name: TenantNoteCount :one
-- graft: readonly, timeout=2s
SELECT COUNT(*) FROM tenant_notes WHERE tenant_id = :tenant;

-- Many notes at once.
-- name: ImportNotes :copyfrom
INSERT INTO notes (title, body, created_at) VALUES (:title, :body, :created_at);

-- name: RenameNote :execrows
UPDATE notes SET title = :title WHERE id = :id;
