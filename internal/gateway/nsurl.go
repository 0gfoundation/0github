package gateway

// nsURL is the path of namespace name's page. It is /name, except for a
// namespace whose name is a path the site serves itself: /install.sh is
// the installer, so a namespace named install.sh (made before the name was
// reserved, #70) is linked as /install.sh/, which still reaches it.
func nsURL(name string) string {
	if name == "install.sh" {
		return "/install.sh/"
	}
	return "/" + name
}
