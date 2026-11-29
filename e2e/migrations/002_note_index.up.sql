-- A read model built from NoteCreated events by the "note-index" consumer.
CREATE TABLE note_index (
    note_id INTEGER PRIMARY KEY,
    title   TEXT    NOT NULL
);
