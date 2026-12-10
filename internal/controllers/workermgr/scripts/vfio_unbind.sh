#!/bin/bash

PRODUCT_CODES=($$PCI_DEVICE_ID_LIST)
VFIO_DEVICES=()

# Find every device to unbind and refuse to touch any of them while one is in use
for PRODUCT_CODE in "${PRODUCT_CODES[@]}"; do
    LSPCI_OUTPUT=$(lspci -nn -d "1002:${PRODUCT_CODE}")

    # Check if LSPCI_OUTPUT is empty
    if [ -z "$LSPCI_OUTPUT" ]; then
        continue
    fi

    while IFS= read -r LINE; do
        PCI_ADDRESS=$(echo "$LINE" | awk '{print $1}')
        VFIO_DEVICE="0000:$PCI_ADDRESS"
        IOMMU_GROUP=$(readlink -f /sys/bus/pci/devices/${VFIO_DEVICE}/iommu_group | awk -F '/' '{print $NF}')
        echo "Group_ID=${IOMMU_GROUP} BUS_ID=${VFIO_DEVICE}"
        if ! lspci -k -s "$PCI_ADDRESS" | grep -q "Kernel driver in use: vfio-pci"; then
            continue
        fi
        # A VFIO group can only be opened once, so this fails while a VM is using it
        if [ -e "/dev/vfio/$IOMMU_GROUP" ] && ! (exec 3<>"/dev/vfio/$IOMMU_GROUP"); then
            echo "Error: GPU device is in use, IOMMU group $IOMMU_GROUP is busy: $VFIO_DEVICE"
            exit 1
        fi
        # Overlapping product codes can match the same device more than once
        if [[ " ${VFIO_DEVICES[*]} " != *" $VFIO_DEVICE "* ]]; then
            VFIO_DEVICES+=("$VFIO_DEVICE")
        fi
    done <<< "$LSPCI_OUTPUT"
done

for VFIO_DEVICE in "${VFIO_DEVICES[@]}"; do
    # Unload the VFIO PCI device
    if ! echo "$VFIO_DEVICE" > /sys/bus/pci/drivers/vfio-pci/unbind; then
        echo "Error: failed to unbind GPU device from vfio-pci: $VFIO_DEVICE"
        exit 1
    fi
    if lspci -k -s "$VFIO_DEVICE" | grep -q "Kernel driver in use: vfio-pci"; then
        echo "Error: GPU device remains bound to vfio-pci: $VFIO_DEVICE"
        exit 1
    fi
done
