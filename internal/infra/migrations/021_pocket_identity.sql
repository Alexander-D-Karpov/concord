-- A separate unique subject lets a password or Google account keep its existing credentials.
ALTER TABLE users ADD COLUMN pocket_subject text UNIQUE;
