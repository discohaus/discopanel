// Imports built-in indexers so their init functions register them
package all

import (
	_ "github.com/discohaus/discopanel/pkg/indexers/fuego"
	_ "github.com/discohaus/discopanel/pkg/indexers/modrinth"
)
