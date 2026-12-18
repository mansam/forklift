# Vantara array credentials

Create the array Secret in the **source Provider namespace** referenced by the StorageMap.
Keep the vSphere login in the separate Provider Secret. Use a dedicated Host Secret for ESXi API cloning.

|key|required or optional|value|
|---|----|-----|
|STORAGE_CA_CERT|optional|Trusted PEM CA bundle. The worker uses the image trust store by default.|
|STORAGE_HOSTNAME|required|Vantara management IPv4 address|
|STORAGE_USERNAME|required|The storage vendor api username|
|STORAGE_PASSWORD|required|The storage vendor api password|
|STORAGE_PORT|required|The storage vendor api port|
|STORAGE_ID|required|storage array serial number|
|HOSTGROUP_ID_LIST|required|list of IO ports and host group IDs, (e.g. CL1-A,1:CL2-B,2:CL4-A,1:CL6-A,1) |
|COPY_SPEED|optional|The background copy speed to be used for the volume copy operation to vVol or RDM. Valid values are: `slower`, `medium`, and `faster`. If not specified, the default value is `slower`.|


## Host Mode Options:

To enable **VOLUME-XCOPY** from the storage end, the following configuration needs to be enabled via **storage-navigator**:

- Identify the port used in the datastore where original vms are present.
- Identify the Host Group name and ID.
- Select Host Mode Options and enable the following:

    - **Mode No. 54**
        - Option Description: *(VAAI)* Support Option for the **EXTENDED COPY** command
        - Status: **Enabled**

    - **Mode No. 63**
        - Option Description: *(VAAI)* Support Option for **vStorage APIs** based on T10 standards
        - Status: **Enabled**

![storage navigator](docs/storage_navigator.png)