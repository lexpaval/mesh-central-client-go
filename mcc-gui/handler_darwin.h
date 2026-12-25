// The path of the app that opens mcrouter:// links, NULL for none.
char *mccLinkApp(void);

// The bundle identifier of the app at a path, NULL without one.
char *mccBundleID(const char *app);

// Makes the app at a path open mcrouter:// links and returns what went
// wrong, NULL if nothing did. Waits for the user if macOS asks them, so not
// for the main thread, which has to run meanwhile.
char *mccTakeLinks(const char *app);
