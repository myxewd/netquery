package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// GraphQL Query Code
const querycode = `
query GetDeviceAndIpByMac($mac: StrFilterLookup!) {
  mac_address_list(filters: { mac_address: $mac }) {
    mac_address
    assigned_object {
      __typename
      ... on InterfaceType {
        id
        name
        device {
          id
          name
          status
        }
        ip_addresses {
          id
          address
          status
        }
        bridge {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
        lag {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
        parent {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
      }
      ... on VMInterfaceType {
        id
        name
        virtual_machine {
          id
          name
          status
        }
        ip_addresses {
          id
          address
          status
        }
      }
    }
  }
}
query GetInterfaceTopology($id: ID!) {
  interface(id: $id) {
    id
    name
    ip_addresses {
      id
      address
      status
    }
    bridge {
      id
    }
    lag {
      id
    }
    parent {
      id
    }
  }
}
query GetVMInterfaceTopology($id: ID!) {
  vm_interface(id: $id) {
    id
    name
    ip_addresses {
      id
      address
      status
    }
    bridge {
      id
    }
    parent {
      id
    }
  }
}
`

type GraphQLRequestBody struct {
	OperationName string                 `json:"operationName"`
	Query         string                 `json:"query"`
	Variables     map[string]interface{} `json:"variables"`
}

type NetBoxClient struct {
	URL        string
	Token      string
	HTTPClient *http.Client
}

type Stack []string

func (s *Stack) Push(v string) {
	*s = append(*s, v)
}

func (s *Stack) Pop() (string, bool) {
	if len(*s) == 0 {
		return "", false
	}
	index := len(*s) - 1
	val := (*s)[index]
	*s = (*s)[:index]
	return val, true
}

func (s *Stack) Peek() (string, bool) {
	if len(*s) == 0 {
		return "", false
	}
	return (*s)[len(*s)-1], true
}

func (s *Stack) IsEmpty() bool {
	return len(*s) == 0
}

func (n *NetBoxClient) doGraphQL(ctx context.Context, queryfunc string, vars map[string]interface{}) ([]byte, error) {
	reqBody := GraphQLRequestBody{
		OperationName: queryfunc,
		Query:         querycode,
		Variables:     vars,
	}
	jsonBytes, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, "POST", n.URL+"/graphql/", bytes.NewBuffer(jsonBytes))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.Token)

	resp, err := n.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("netbox api returned status %d", resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

var endpoint string
var token string

func main() {
	endpoint = strings.TrimSpace(os.Getenv("WS_NETBOX_ENDPOINT"))
	token = strings.TrimSpace(os.Getenv("WS_NETBOX_TOKEN"))
	route := strings.TrimSpace(os.Getenv("WS_ROUTE"))
	if endpoint == "" {
		log.Fatal("ERROR: Environment variable 'WS_NETBOX_ENDPOINT' is required but not set.")
	}
	if token == "" {
		log.Fatal("ERROR: Environment variable 'WS_NETBOX_TOKEN' is required but not set.")
	}
	endpoint = strings.TrimSuffix(endpoint, "/")

	r := gin.Default()

	if route == "" {
		route = "/api/v1/mac2ip"
	} else {
		route = strings.TrimSuffix(route, "/")
	}
	r.GET(route, handler)

	r.Run(":8080")
}

func handler(c *gin.Context) {
	nb := &NetBoxClient{
		URL:   endpoint,
		Token: token,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
	mac := strings.ToUpper(strings.TrimSpace(c.Query("mac")))
	if mac == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "parameter 'mac' is required"})
		return
	}

	ctx := c.Request.Context()
	var macQueryRet []byte
	macQueryRet, err := nb.doGraphQL(ctx, "GetDeviceAndIpByMac", map[string]interface{}{
		"mac": map[string]interface{}{
			"exact": mac,
		},
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query: " + err.Error()})
		return
	}

	if gjson.GetBytes(macQueryRet, "data.mac_address_list.#").Int() == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	interfaceType := gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.__typename").String()
	var ipaddr, machineName, interfaceName, interfaceID, queryFuncName string
	var s Stack
	checked := make(map[string]struct{})
	status := 0
	maxDepth := 20
	nowDepth := 0
MainLoop:
	for ipaddr == "" && nowDepth < maxDepth {
		switch interfaceType {
		case "InterfaceType":
			queryFuncName = "GetInterfaceTopology"
			if status == 0 {
				interfaceID = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.id").String()
				machineName = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.device.name").String()
				interfaceName = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.name").String()
				// check if ip exist on this interface
				if ipaddr = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.ip_addresses.0.address").String(); ipaddr != "" {
					break
				} else {
					// notfound on this layer, start recursion
					status = 1
					s.Push(interfaceID)
				}
			} else {
				// recurse stage
				if ipaddr = gjson.GetBytes(macQueryRet, "data.interface.ip_addresses.0.address").String(); ipaddr != "" {
					interfaceID = gjson.GetBytes(macQueryRet, "data.interface.id").String()
					interfaceName = gjson.GetBytes(macQueryRet, "data.interface.name").String()
					break
				} else {
					// add uplayer interface to stack
					if gjson.GetBytes(macQueryRet, "data.interface.bridge.id").String() != "" {
						s.Push(gjson.GetBytes(macQueryRet, "data.interface.bridge.id").String())
					}
					if gjson.GetBytes(macQueryRet, "data.interface.parent.id").String() != "" {
						s.Push(gjson.GetBytes(macQueryRet, "data.interface.parent.id").String())
					}
					if gjson.GetBytes(macQueryRet, "data.interface.lag.id").String() != "" {
						s.Push(gjson.GetBytes(macQueryRet, "data.interface.lag.id").String())
					}
				}
			}

		case "VMInterfaceType":
			queryFuncName = "GetVMInterfaceTopology"
			if status == 0 {
				machineName = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.virtual_machine.name").String()
				interfaceID = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.id").String()
				interfaceName = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.name").String()
				if ipaddr = gjson.GetBytes(macQueryRet, "data.mac_address_list.#(mac_address=="+mac+").assigned_object.ip_addresses.0.address").String(); ipaddr != "" {
					break
				} else {
					status = 1
					s.Push(interfaceID)
				}
			} else {
				// recurse stage
				if ipaddr = gjson.GetBytes(macQueryRet, "data.vm_interface.ip_addresses.0.address").String(); ipaddr != "" {
					interfaceID = gjson.GetBytes(macQueryRet, "data.vm_interface.id").String()
					interfaceName = gjson.GetBytes(macQueryRet, "data.vm_interface.name").String()
					break
				} else {
					// add both bridge and parent interface to stack
					if gjson.GetBytes(macQueryRet, "data.vm_interface.bridge.id").String() != "" {
						s.Push(gjson.GetBytes(macQueryRet, "data.vm_interface.bridge.id").String())
					}
					if gjson.GetBytes(macQueryRet, "data.vm_interface.parent.id").String() != "" {
						s.Push(gjson.GetBytes(macQueryRet, "data.vm_interface.parent.id").String())
					}
				}
			}
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "unknown interface type"})
			return
		}
		// here, we should use interface query function
		ifchecked := true
		var nextInterfaceID string
		for ifchecked {
			if s.IsEmpty() {
				break MainLoop
			} else {
				nextInterfaceID, _ = s.Pop()
			}
			// Check if interface has already been checked
			if _, exists := checked[nextInterfaceID]; !exists {
				ifchecked = false
			}
			checked[nextInterfaceID] = struct{}{}
		}

		macQueryRet, err = nb.doGraphQL(ctx, queryFuncName, map[string]interface{}{
			"id": nextInterfaceID,
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query: " + err.Error()})
			return
		}
		nowDepth++
	}
	if ipaddr == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"error":       nil,
		"mac_address": mac,
		"interface":   interfaceName,
		"machine":     machineName,
		"ip_address":  ipaddr,
	})
}
