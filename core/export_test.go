package core

import "time"

// SetCRDListDelay delays the first CRD list of clusters connected afterwards.
func SetCRDListDelay(d time.Duration) { crdListDelay.Store(int64(d)) }

// PodMetricsPolls reports whether the pod metrics poller of a context runs and
// how many polls it started.
func PodMetricsPolls(c *Core, context string) (running bool, polls int) {
	return c.podMetricsPolls(context)
}

// SetDiscoveryWriteDelay delays every discovery refresh before it stores its result.
func SetDiscoveryWriteDelay(d time.Duration) { discoveryWriteDelay.Store(int64(d)) }

// RefreshDiscovery starts a discovery refresh of a connected context in the background.
func RefreshDiscovery(c *Core, context string) {
	if cl := c.existingCluster(context); cl != nil {
		go cl.refreshDiscovery()
	}
}
