package platform

import "golang.org/x/sys/windows/registry"

// MachineID returns a stable ID of this computer (the MachineGuid Windows
// makes when it is installed), or "" if it cannot be read.
func MachineID() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer k.Close()
	id, _, err := k.GetStringValue("MachineGuid")
	if err != nil {
		return ""
	}
	return id
}
