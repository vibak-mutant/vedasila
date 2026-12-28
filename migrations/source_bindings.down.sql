-- Run by hand after every replica has stopped. The next start with Workspaces
-- then builds the index of each source again.
DROP TABLE IF EXISTS source_bindings;
