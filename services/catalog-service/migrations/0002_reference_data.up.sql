-- Reference data: product categories and Afghan mobile operators.
-- The final operator list and prefixes must be confirmed with the supplier
-- (CLAUDE.md §2.2); operators are switched off with active = false, never deleted.
INSERT INTO categories (slug, name_fa, name_prs, name_en, sort_order) VALUES
    ('airtime',      'شارژ',         'کریدت',        'Airtime',      10),
    ('data-bundles', 'بسته اینترنت', 'بسته انترنت', 'Data bundles', 20);

INSERT INTO operators (code, name, country_code, msisdn_prefixes) VALUES
    ('AWCC',     'Afghan Wireless', 'AF', '{+9370,+9371}'),
    ('ROSHAN',   'Roshan',          'AF', '{+9379,+9372}'),
    ('ETISALAT', 'Etisalat',        'AF', '{+9378,+9373}'),
    ('MTN',      'MTN',             'AF', '{+9377,+9376}'),
    ('SALAAM',   'Salaam',          'AF', '{+9374}');
