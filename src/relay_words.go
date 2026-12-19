package main

// Random relay addresses are an adjective and a noun, such as mossy-otter:
// short, easy to say to a friend, and harmless in any pairing. The lists
// stay away from anything that could read as an official Minecraft name.
// 160 × 160 gives 25,600 pairs; the relay adds a number if they ever run out.

var relayAdjectives = []string{
	"amber", "ancient", "arctic", "autumn", "azure", "bold", "brave", "breezy", "bright", "brisk",
	"bubbly", "calm", "candid", "cheery", "chilly", "clever", "cloudy", "cobalt", "comfy", "copper",
	"coral", "cosmic", "cozy", "crisp", "curious", "dapper", "daring", "dawn", "deep", "dewy",
	"dizzy", "dreamy", "dusky", "dusty", "eager", "early", "earthy", "electric", "emerald", "epic",
	"fancy", "fearless", "feisty", "fern", "fiery", "fluffy", "foggy", "frosty", "fuzzy", "gentle",
	"giant", "glad", "gleaming", "glowing", "golden", "grand", "grassy", "groovy", "happy", "hardy",
	"hazel", "hearty", "hidden", "hollow", "honey", "humble", "icy", "indigo", "ivory", "jade",
	"jazzy", "jolly", "jumpy", "keen", "kind", "leafy", "lively", "lofty", "loyal", "lucky",
	"lunar", "lush", "magic", "maple", "marble", "mellow", "merry", "mighty", "minty", "misty",
	"modest", "mossy", "nimble", "noble", "north", "oaken", "ocean", "olive", "orbit", "pebble",
	"peppy", "plucky", "polar", "polite", "proud", "quick", "quiet", "quirky", "rainy", "rapid",
	"rocky", "rosy", "royal", "rugged", "rustic", "rusty", "sandy", "scarlet", "shady", "shiny",
	"silent", "silky", "silver", "sleepy", "slick", "smooth", "snowy", "solar", "sparkly", "speedy",
	"spicy", "spry", "starry", "steady", "stony", "stormy", "sturdy", "sunny", "super", "swift",
	"teal", "tidal", "tidy", "tiny", "toasty", "tropic", "trusty", "velvet", "vivid", "wandering",
	"warm", "wavy", "west", "whimsy", "wild", "windy", "wise", "witty", "woolly", "zesty",
}

var relayNouns = []string{
	"acorn", "alpaca", "anchor", "apple", "aspen", "atlas", "aurora", "badger", "bamboo", "basil",
	"bay", "beacon", "bear", "beaver", "birch", "bison", "bluff", "boulder", "breeze", "brook",
	"butte", "cabin", "cactus", "canyon", "caper", "cascade", "castle", "cedar", "cliff", "clover",
	"comet", "compass", "condor", "coral", "cove", "coyote", "crane", "crater", "creek", "cricket",
	"crow", "dune", "eagle", "echo", "ember", "falcon", "ferret", "finch", "fjord", "flint",
	"forest", "fox", "frog", "gecko", "geyser", "glacier", "glade", "goat", "goose", "granite",
	"grotto", "grove", "gull", "harbor", "hare", "hawk", "hedgehog", "heron", "hill", "hollow",
	"island", "jackal", "jaguar", "kayak", "kestrel", "kiwi", "koala", "lagoon", "lake", "lantern",
	"lark", "lemur", "lichen", "lily", "llama", "lotus", "lynx", "magpie", "mammoth", "marsh",
	"meadow", "mesa", "meteor", "mink", "moon", "moose", "moth", "nebula", "newt", "oak",
	"oasis", "orca", "osprey", "otter", "owl", "panda", "parrot", "peak", "pelican", "penguin",
	"pine", "plateau", "plover", "pond", "puffin", "quail", "quartz", "rabbit", "raccoon", "rapids",
	"raven", "reef", "ridge", "river", "robin", "rocket", "salmon", "sequoia", "shore", "sparrow",
	"spruce", "squid", "star", "stork", "summit", "swan", "thicket", "thunder", "tiger", "toad",
	"tortoise", "trail", "trout", "tulip", "tundra", "turtle", "valley", "violet", "volcano", "walrus",
	"wave", "whale", "willow", "wolf", "wombat", "wren", "yak", "yeti", "zebra", "zephyr",
}
