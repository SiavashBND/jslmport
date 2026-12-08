-- Pashto (ps) as a profile language.
ALTER TABLE profile.profiles DROP CONSTRAINT profiles_language_check;
ALTER TABLE profile.profiles ADD CONSTRAINT profiles_language_check CHECK (language IN ('fa', 'prs', 'ps', 'en'));
