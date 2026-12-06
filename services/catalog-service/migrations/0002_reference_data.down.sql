DELETE FROM operators WHERE code IN ('AWCC', 'ROSHAN', 'ETISALAT', 'MTN', 'SALAAM')
    AND NOT EXISTS (SELECT 1 FROM products p WHERE p.operator_id = operators.id);
DELETE FROM categories WHERE slug IN ('airtime', 'data-bundles')
    AND NOT EXISTS (SELECT 1 FROM products p WHERE p.category_id = categories.id);
