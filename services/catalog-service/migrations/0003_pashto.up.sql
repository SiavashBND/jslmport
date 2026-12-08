-- Pashto names next to Persian, Dari and English. Optional (empty = not yet
-- translated) until a native speaker has reviewed them; clients fall back to Dari.
ALTER TABLE categories ADD COLUMN name_ps text NOT NULL DEFAULT '' CHECK (char_length(name_ps) <= 200);
ALTER TABLE products   ADD COLUMN name_ps text NOT NULL DEFAULT '' CHECK (char_length(name_ps) <= 200);

-- Draft translations, pending review (docs/i18n/pashto-review.md).
UPDATE categories SET name_ps = 'کرېډیټ'           WHERE slug = 'airtime';
UPDATE categories SET name_ps = 'د انټرنېټ بستې' WHERE slug = 'data-bundles';
