UPDATE profile.profiles SET language = 'prs' WHERE language = 'ps';
ALTER TABLE profile.profiles DROP CONSTRAINT profiles_language_check;
ALTER TABLE profile.profiles ADD CONSTRAINT profiles_language_check CHECK (language IN ('fa', 'prs', 'en'));
