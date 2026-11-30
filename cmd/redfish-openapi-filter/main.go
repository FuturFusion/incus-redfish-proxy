package main

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

var includedPaths = map[string]bool{
	"/redfish/v1/":                                                   true,
	"/redfish/v1/Managers":                                           true,
	"/redfish/v1/Managers/{ManagerId}":                               true,
	"/redfish/v1/Managers/{ManagerId}/VirtualMedia":                  true,
	"/redfish/v1/Managers/{ManagerId}/VirtualMedia/{VirtualMediaId}": true,
	"/redfish/v1/Managers/{ManagerId}/VirtualMedia/{VirtualMediaId}/Actions/VirtualMedia.EjectMedia":  true,
	"/redfish/v1/Managers/{ManagerId}/VirtualMedia/{VirtualMediaId}/Actions/VirtualMedia.InsertMedia": true,
	"/redfish/v1/Systems":                                                                                             true,
	"/redfish/v1/Systems/{ComputerSystemId}":                                                                          true,
	"/redfish/v1/Systems/{ComputerSystemId}/Actions/ComputerSystem.Reset":                                             true,
	"/redfish/v1/Systems/{ComputerSystemId}/Bios":                                                                     true,
	"/redfish/v1/Systems/{ComputerSystemId}/LogServices":                                                              true,
	"/redfish/v1/Systems/{ComputerSystemId}/LogServices/{LogServiceId}":                                               true,
	"/redfish/v1/Systems/{ComputerSystemId}/LogServices/{LogServiceId}/Entries":                                       true,
	"/redfish/v1/Systems/{ComputerSystemId}/LogServices/{LogServiceId}/Entries/{LogEntryId}":                          true,
	"/redfish/v1/Systems/{ComputerSystemId}/Processors":                                                               true,
	"/redfish/v1/Systems/{ComputerSystemId}/Processors/{ProcessorId}":                                                 true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot":                                                               true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases":                                           true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases/{DatabaseId}":                              true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases/{DatabaseId}/Certificates":                 true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases/{DatabaseId}/Certificates/{CertificateId}": true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases/{DatabaseId}/Signatures":                   true,
	"/redfish/v1/Systems/{ComputerSystemId}/SecureBoot/SecureBootDatabases/{DatabaseId}/Signatures/{SignatureId}":     true,
}

var incudedPathPrefixes = []string{
	// "/redfish/v1/Managers/{ManagerId}/VirtualMedia",
	// "/redfish/v1/SessionService",
	// "/redfish/v1/Systems/{ComputerSystemId}/Bios",
	// "/redfish/v1/Systems/{ComputerSystemId}/SecureBoot",
}

func main() {
	if len(os.Args) < 3 {
		fmt.Println("usage: redfish-openapi-filter <source-filename> <output-filename>")
		os.Exit(1)
	}

	source := os.Args[1]
	output := os.Args[2]

	in, err := os.Open(source)
	die(err)
	defer in.Close()

	dec := yaml.NewDecoder(in)

	data := struct {
		Components map[string]any `yaml:"components"`
		Info       map[string]any `yaml:"info"`
		OpenAPI    string         `yaml:"openapi"`
		Paths      map[string]any `yaml:"paths"`
	}{}

	err = dec.Decode(&data)
	die(err)

	for path := range data.Paths {
		if match(path) {
			continue
		}

		delete(data.Paths, path)
	}

	f, err := os.OpenFile(output, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	die(err)
	defer f.Close()

	enc := yaml.NewEncoder(f)
	enc.SetIndent(2)
	defer func() {
		_ = enc.Close()
	}()

	err = enc.Encode(data)
	die(err)
}

func match(path string) bool {
	if includedPaths[path] {
		return true
	}

	return slices.ContainsFunc(incudedPathPrefixes, func(prefix string) bool {
		return strings.HasPrefix(path, prefix)
	})
}

func die(err error) {
	if err != nil {
		panic(err)
	}
}
