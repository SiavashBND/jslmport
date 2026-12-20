DROP TRIGGER IF EXISTS fx_rates_no_truncate ON fx_rates;
DROP TRIGGER IF EXISTS fx_rates_append_only ON fx_rates;
DROP FUNCTION IF EXISTS fx_rates_append_only();
DROP TABLE IF EXISTS change_requests;
DROP FUNCTION IF EXISTS change_requests_final();
