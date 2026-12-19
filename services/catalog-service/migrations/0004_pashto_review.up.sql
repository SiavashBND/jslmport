-- Pashto review of 2026-12: "بستې" (bundles) became "پېکېجونه" (packages).
-- Still pending: the final word for "bundle" (بسته / پېکېج / کڅوړه), see
-- docs/i18n/pashto-review.md. Only the draft value is replaced, so a name
-- an admin already changed by hand is left alone.
UPDATE categories SET name_ps = 'د انټرنېټ پېکېجونه'
 WHERE slug = 'data-bundles' AND name_ps = 'د انټرنېټ بستې';
