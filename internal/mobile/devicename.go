package mobile

import "regexp"

// appleIdentifier is an Apple model identifier: "iPhone15,2", "iPad13,4".
var appleIdentifier = regexp.MustCompile(`^(iPhone|iPad|iPod)[0-9]+,[0-9]+$`)

// appleModels names the iPhones by their model identifiers. A model that
// is not here (a newer one) is called "iPhone" (or "iPad"), as UIDevice
// calls every one of them.
var appleModels = map[string]string{
	"iPhone10,1": "iPhone 8", "iPhone10,4": "iPhone 8",
	"iPhone10,2": "iPhone 8 Plus", "iPhone10,5": "iPhone 8 Plus",
	"iPhone10,3": "iPhone X", "iPhone10,6": "iPhone X",
	"iPhone11,2": "iPhone XS", "iPhone11,4": "iPhone XS Max", "iPhone11,6": "iPhone XS Max", "iPhone11,8": "iPhone XR",
	"iPhone12,1": "iPhone 11", "iPhone12,3": "iPhone 11 Pro", "iPhone12,5": "iPhone 11 Pro Max",
	"iPhone12,8": "iPhone SE (2nd generation)",
	"iPhone13,1": "iPhone 12 mini", "iPhone13,2": "iPhone 12", "iPhone13,3": "iPhone 12 Pro", "iPhone13,4": "iPhone 12 Pro Max",
	"iPhone14,4": "iPhone 13 mini", "iPhone14,5": "iPhone 13", "iPhone14,2": "iPhone 13 Pro", "iPhone14,3": "iPhone 13 Pro Max",
	"iPhone14,6": "iPhone SE (3rd generation)",
	"iPhone14,7": "iPhone 14", "iPhone14,8": "iPhone 14 Plus", "iPhone15,2": "iPhone 14 Pro", "iPhone15,3": "iPhone 14 Pro Max",
	"iPhone15,4": "iPhone 15", "iPhone15,5": "iPhone 15 Plus", "iPhone16,1": "iPhone 15 Pro", "iPhone16,2": "iPhone 15 Pro Max",
	"iPhone17,3": "iPhone 16", "iPhone17,4": "iPhone 16 Plus", "iPhone17,1": "iPhone 16 Pro", "iPhone17,2": "iPhone 16 Pro Max",
	"iPhone17,5": "iPhone 16e",
}

// appleModel turns an Apple model identifier into the model's name;
// ok is false for anything else.
func appleModel(id string) (name string, ok bool) {
	m := appleIdentifier.FindStringSubmatch(id)
	if m == nil {
		return "", false
	}
	if n, ok := appleModels[id]; ok {
		return n, true
	}
	if m[1] == "iPod" {
		return "iPod touch", true
	}
	return m[1], true
}
