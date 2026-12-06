-- End-user roles live in identity. Back-office staff (superadmin, ops,
-- finance, support) are managed by admin-service (Django); their roles are
-- listed here only so that service-account tokens can carry them.
INSERT INTO roles (code, description) VALUES
    ('customer',   'End user buying top-ups'),
    ('superadmin', 'Back office: everything'),
    ('ops',        'Back office: orders and providers'),
    ('finance',    'Back office: payments, refunds, FX rates'),
    ('support',    'Back office: read-only support');

INSERT INTO permissions (code, description) VALUES
    ('profile:read:own',   'Read own profile'),
    ('profile:write:own',  'Edit own profile and addresses'),
    ('orders:create',      'Create orders'),
    ('orders:read:own',    'Read own orders'),
    ('orders:cancel:own',  'Cancel own unpaid orders'),
    ('orders:read:any',    'Read all orders'),
    ('orders:retry',       'Retry supplier fulfilment'),
    ('orders:refund',      'Refund orders'),
    ('catalog:write',      'Manage operators and products'),
    ('pricing:write',      'Manage FX rates and pricing rules'),
    ('providers:read',     'See provider health'),
    ('users:read',         'See users');

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r JOIN permissions p ON
    (r.code = 'customer'   AND p.code IN ('profile:read:own', 'profile:write:own', 'orders:create', 'orders:read:own', 'orders:cancel:own'))
 OR (r.code = 'superadmin')
 OR (r.code = 'ops'        AND p.code IN ('orders:read:any', 'orders:retry', 'catalog:write', 'providers:read', 'users:read'))
 OR (r.code = 'finance'    AND p.code IN ('orders:read:any', 'orders:refund', 'pricing:write', 'users:read'))
 OR (r.code = 'support'    AND p.code IN ('orders:read:any', 'providers:read', 'users:read'));
