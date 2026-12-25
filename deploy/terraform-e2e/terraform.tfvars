# Shared non-secret configuration for the persistent e2e environment.
project_id                  = "planetscale-karp-gcp-e2e"
region                      = "asia-southeast1"
location                    = "asia-southeast1"
node_locations              = ["asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"]
system_node_locations       = ["asia-southeast1-b"]
prefix                      = "karpenter-e2e"
controller_role_id          = "karpenter_controller"
datapath_provider           = "ADVANCED_DATAPATH"
cloud_observability_enabled = false
vpa_enabled                 = true # the vpa e2e suite needs the VerticalPodAutoscaler CRD
system_machine_type         = "n2-standard-2"
release_channel             = "REGULAR"
min_master_version          = "1.37" # STABLE does not offer 1.37 yet
node_creation_mode          = "VIA_CONTROL_PLANE"
primary_cidr                = "10.0.0.0/20"
pods_cidr                   = "10.4.0.0/14"
services_cidr               = "10.8.0.0/20"
control_plane_cidr          = "10.12.0.0/28"
# Sizes match the retired setup script: small /22, large /20.
additional_pod_ranges = {
  karpenter-e2e-pods-small = "10.13.0.0/22"
  karpenter-e2e-pods-large = "10.14.0.0/20"
}
