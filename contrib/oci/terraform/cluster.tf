# OKE cluster with a private Kubernetes API endpoint (reached through the
# Bastion service), VCN-native pod networking and the public load balancer
# subnet as the default for Services; a private load balancer is chosen per
# Service with the oci-load-balancer-subnet1 annotation (RFC-0036). One node
# pool of flexible-shape workers in the private worker subnet.

resource "oci_containerengine_cluster" "this" {
  compartment_id     = local.compartment_id
  name               = var.name
  kubernetes_version = var.kubernetes_version
  vcn_id             = oci_core_vcn.this.id
  type               = var.cluster_type

  cluster_pod_network_options {
    cni_type = "OCI_VCN_IP_NATIVE"
  }

  endpoint_config {
    subnet_id            = oci_core_subnet.this["api"].id
    is_public_ip_enabled = false
    nsg_ids              = [oci_core_network_security_group.api.id]
  }

  options {
    service_lb_subnet_ids = [oci_core_subnet.this["lb_public"].id]

    kubernetes_network_config {
      services_cidr = var.services_cidr
    }

    add_ons {
      is_kubernetes_dashboard_enabled = false
      is_tiller_enabled               = false
    }
  }

  # NSG rules must exist before the control plane comes up.
  depends_on = [oci_core_network_security_group_security_rule.this]
}

# The OKE node image for this Kubernetes version and the shape's architecture.
data "oci_containerengine_node_pool_option" "this" {
  node_pool_option_id = "all"
  compartment_id      = local.compartment_id
}

locals {
  node_arch = can(regex("A1", var.node_shape)) ? "aarch64" : "x86_64"
  k8s_bare  = trimprefix(var.kubernetes_version, "v")
  node_images = [
    for s in data.oci_containerengine_node_pool_option.this.sources : s.image_id
    if can(regex("OKE-${replace(local.k8s_bare, ".", "\\.")}", s.source_name))
    && can(regex("Oracle-Linux-8", s.source_name))
    && !can(regex("GPU", s.source_name))
    && (local.node_arch == "aarch64" ? can(regex("aarch64", s.source_name)) : !can(regex("aarch64", s.source_name)))
  ]
  node_image_id = length(local.node_images) > 0 ? local.node_images[0] : null
}

# Every node pool boots with node-cloud-init.sh.tftpl: grow the root
# filesystem to the boot volume, then OKE's bootstrap (#45). The apps pool's
# copy also hands the kubelet the registry-trust taint (#44, below), and the
# build pool's the taint that keeps everything but builds away. A change
# applies to nodes created afterwards; existing nodes keep their first boot.
locals {
  node_user_data = base64encode(templatefile("${path.module}/node-cloud-init.sh.tftpl", { kubelet_args = "" }))
  apps_user_data = base64encode(templatefile("${path.module}/node-cloud-init.sh.tftpl", {
    kubelet_args = var.registry_trust_taint ? "--kubelet-extra-args \"--register-with-taints=shpyrd.io/registry-trust=pending:NoSchedule\"" : ""
  }))
  builds_user_data = base64encode(templatefile("${path.module}/node-cloud-init.sh.tftpl", {
    kubelet_args = "--kubelet-extra-args \"--register-with-taints=shpyrd.io/pool=builds:NoSchedule\""
  }))
}

resource "oci_containerengine_node_pool" "workers" {
  cluster_id         = oci_containerengine_cluster.this.id
  compartment_id     = local.compartment_id
  name               = "workers"
  kubernetes_version = var.kubernetes_version
  node_shape         = var.node_shape
  ssh_public_key     = local.ssh_public_key
  node_metadata      = { user_data = local.node_user_data }

  node_shape_config {
    ocpus         = var.node_ocpus
    memory_in_gbs = var.node_memory_gb
  }

  node_source_details {
    source_type             = "IMAGE"
    image_id                = local.node_image_id
    boot_volume_size_in_gbs = var.node_boot_volume_gb
  }

  # The platform pool (RFC-0077): the installer puts every pod of the
  # platform here, and the projects' data too when there is no data pool.
  initial_node_labels {
    key   = "shpyrd.io/pool"
    value = "platform"
  }

  node_config_details {
    size    = var.node_count
    nsg_ids = [oci_core_network_security_group.workers.id]


    placement_configs {
      availability_domain = local.ad
      subnet_id           = oci_core_subnet.this["workers"].id
    }

    node_pool_pod_network_option_details {
      cni_type          = "OCI_VCN_IP_NATIVE"
      pod_subnet_ids    = [oci_core_subnet.this["pods"].id]
      pod_nsg_ids       = [oci_core_network_security_group.pods.id]
      max_pods_per_node = var.max_pods_per_node
    }
  }

  lifecycle {
    precondition {
      condition     = local.node_image_id != null
      error_message = "No ${local.node_arch} OKE image for Kubernetes ${var.kubernetes_version} in this region."
    }
  }
}

# The apps pool (RFC-0077): application processes, builds and one-off runs.
# Labelled, and the platform's pods are pinned to the platform pool, so
# only pods that ask for it land here; the cluster autoscaler scales it
# between apps_min_count and apps_max_count. The initial size is the
# minimum (or 1, so the pool exists); the autoscaler owns the count from
# then on — Terraform ignores changes to it.
# A new apps node is Ready before the registry-nodes DaemonSet has written
# the platform CA, and project pods scheduled in that gap fail to pull from
# the in-cluster registry (shpyrd-io/shpyrd#44). OKE node pools have no
# taint field, so the kubelet registers the node with the taint itself,
# through the pool's cloud-init (local.apps_user_data); the DaemonSet
# removes it after the CA.
resource "oci_containerengine_node_pool" "apps" {
  count = var.apps_max_count > 0 ? 1 : 0

  cluster_id         = oci_containerengine_cluster.this.id
  compartment_id     = local.compartment_id
  name               = "apps"
  kubernetes_version = var.kubernetes_version
  node_shape         = var.node_shape
  ssh_public_key     = local.ssh_public_key
  node_metadata      = { user_data = local.apps_user_data }

  node_shape_config {
    ocpus         = var.apps_node_ocpus
    memory_in_gbs = var.apps_node_memory_gb
  }

  node_source_details {
    source_type             = "IMAGE"
    image_id                = local.node_image_id
    boot_volume_size_in_gbs = var.node_boot_volume_gb
  }

  initial_node_labels {
    key   = "shpyrd.io/pool"
    value = "apps"
  }

  node_config_details {
    size    = max(var.apps_min_count, 1)
    nsg_ids = [oci_core_network_security_group.workers.id]

    placement_configs {
      availability_domain = local.ad
      subnet_id           = oci_core_subnet.this["workers"].id
    }

    node_pool_pod_network_option_details {
      cni_type          = "OCI_VCN_IP_NATIVE"
      pod_subnet_ids    = [oci_core_subnet.this["pods"].id]
      pod_nsg_ids       = [oci_core_network_security_group.pods.id]
      max_pods_per_node = var.max_pods_per_node
    }
  }

  # OKE node pools have no taint field; the pool is kept for apps by
  # selectors on both sides instead — apps select "apps", stateful
  # workloads select "platform" (RFC-0077).
  lifecycle {
    ignore_changes = [node_config_details[0].size]
    precondition {
      condition     = local.node_image_id != null
      error_message = "No ${local.node_arch} OKE image for Kubernetes ${var.kubernetes_version} in this region."
    }
  }
}

# The build pool (shpyrd-spec-013): Dockerfile builds and nothing else, away
# from the machines that run apps. Enabled when builds_max_count > 0. Its
# nodes register with the pool's label as a taint too, which only a
# Dockerfile build and the DaemonSets tolerate. The autoscaler owns the
# count between builds_min_count and builds_max_count, as on the apps pool.
# No registry-trust taint: these nodes pull no image of a project.
resource "oci_containerengine_node_pool" "builds" {
  count = var.builds_max_count > 0 ? 1 : 0

  cluster_id         = oci_containerengine_cluster.this.id
  compartment_id     = local.compartment_id
  name               = "builds"
  kubernetes_version = var.kubernetes_version
  node_shape         = var.node_shape
  ssh_public_key     = local.ssh_public_key
  node_metadata      = { user_data = local.builds_user_data }

  node_shape_config {
    ocpus         = var.builds_node_ocpus
    memory_in_gbs = var.builds_node_memory_gb
  }

  node_source_details {
    source_type             = "IMAGE"
    image_id                = local.node_image_id
    boot_volume_size_in_gbs = var.node_boot_volume_gb
  }

  initial_node_labels {
    key   = "shpyrd.io/pool"
    value = "builds"
  }

  node_config_details {
    size    = var.builds_min_count
    nsg_ids = [oci_core_network_security_group.workers.id]

    placement_configs {
      availability_domain = local.ad
      subnet_id           = oci_core_subnet.this["workers"].id
    }

    node_pool_pod_network_option_details {
      cni_type          = "OCI_VCN_IP_NATIVE"
      pod_subnet_ids    = [oci_core_subnet.this["pods"].id]
      pod_nsg_ids       = [oci_core_network_security_group.pods.id]
      max_pods_per_node = var.max_pods_per_node
    }
  }

  lifecycle {
    ignore_changes = [node_config_details[0].size]
    precondition {
      condition     = var.apps_max_count > 0
      error_message = "The build pool needs an apps pool (apps_max_count > 0): the autoscaler that sizes it is set up with that one."
    }
    precondition {
      condition     = var.builds_max_count >= var.builds_min_count
      error_message = "builds_max_count must be at least builds_min_count."
    }
    precondition {
      condition     = local.node_image_id != null
      error_message = "No ${local.node_arch} OKE image for Kubernetes ${var.kubernetes_version} in this region."
    }
  }
}

# The data pool (RFC-0077 Q1): customer databases and Redis, separate from
# the platform pool so the platform nodes are not affected by database load.
# Enabled when data_max_count > 0. Its size is data_min_count and Terraform
# owns it: databases are never evicted by a utilisation threshold, so the
# autoscaler has nothing to decide here. Growth is a tfvars change and an
# apply (the storage plan says when: requested memory past 70 % of a node,
# no node with 4.5 GiB free, or a node's block-volume attachments past 24).
resource "oci_containerengine_node_pool" "data" {
  count = var.data_max_count > 0 ? 1 : 0

  cluster_id         = oci_containerengine_cluster.this.id
  compartment_id     = local.compartment_id
  name               = "data"
  kubernetes_version = var.kubernetes_version
  node_shape         = var.node_shape
  ssh_public_key     = local.ssh_public_key
  node_metadata      = { user_data = local.node_user_data }

  node_shape_config {
    ocpus         = var.data_node_ocpus
    memory_in_gbs = var.data_node_memory_gb
  }

  node_source_details {
    source_type             = "IMAGE"
    image_id                = local.node_image_id
    boot_volume_size_in_gbs = var.node_boot_volume_gb
  }

  initial_node_labels {
    key   = "shpyrd.io/pool"
    value = "data"
  }

  node_config_details {
    size    = var.data_min_count
    nsg_ids = [oci_core_network_security_group.workers.id]

    placement_configs {
      availability_domain = local.ad
      subnet_id           = oci_core_subnet.this["workers"].id
    }

    node_pool_pod_network_option_details {
      cni_type          = "OCI_VCN_IP_NATIVE"
      pod_subnet_ids    = [oci_core_subnet.this["pods"].id]
      pod_nsg_ids       = [oci_core_network_security_group.pods.id]
      max_pods_per_node = var.max_pods_per_node
    }
  }

  lifecycle {
    precondition {
      condition     = local.node_image_id != null
      error_message = "No ${local.node_arch} OKE image for Kubernetes ${var.kubernetes_version} in this region."
    }
  }
}

# Bastion service (free): port-forwarding sessions to the API endpoint and
# ssh to the workers, from the allowed client addresses only.
resource "oci_bastion_bastion" "this" {
  bastion_type                 = "STANDARD"
  compartment_id               = local.compartment_id
  target_subnet_id             = oci_core_subnet.this["bastion"].id
  name                         = local.bastion_name
  client_cidr_block_allow_list = local.admin_cidrs
  max_session_ttl_in_seconds   = 10800
}
