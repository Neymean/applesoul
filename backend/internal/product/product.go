package product

const (
	// Name is the internal identifier: Linux data directory, browser storage keys.
	// It stays "appleseum" so data stays compatible with the upstream project.
	Name                = "appleseum"
	// DataDisplayName names the Windows and macOS data directories (kept for compatibility).
	DataDisplayName     = "Appleseum"
	// Command is the executable name users run.
	Command             = "applesoul"
	DisplayName         = "Applesoul"
	Tagline             = "Your apps are here"
	TaglineRu           = "Ваши приложения здесь"
	RepositoryUrl       = "https://github.com/Neymean/applesoul"
	DefaultHttpPort     = "8080"
	DefaultManifestPort = "8443"
)

// Release builds override Version with -ldflags -X.
var Version = "1.0.0"
