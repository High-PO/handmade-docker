// Package container 는 "컨테이너 한 개"를 만드는 부분이다. runc 가 하는 일의 축소판.
//
// 부모(Start)와 자식(Init)으로 나뉜다.
//
//	부모: clone(CLONE_NEW*) 으로 자식을 만들고, cgroup·veth 를 붙인 뒤 설정을 넘겨준다.
//	자식: 새 네임스페이스 안에서 rootfs 를 조립하고 pivot_root 한 뒤 사용자 명령으로 execve 한다.
package container

// Spec 은 부모가 자식(mango init)에게 파이프로 넘겨주는 설정이다.
// runc 의 config.json 에 해당한다.
type Spec struct {
	ID       string   `json:"id"`
	Hostname string   `json:"hostname"`
	Args     []string `json:"args"` // 실행할 명령. Args[0] 은 컨테이너 안 PATH 에서 찾는다.
	Env      []string `json:"env"`
	Cwd      string   `json:"cwd"`

	// Layers 는 읽기 전용 레이어 디렉터리들이다. 아래(base) → 위 순서.
	Layers []string `json:"layers"`
	// Dir 밑에 upper/ work/ merged/ 를 만들어 overlayfs 로 합친다.
	Dir string `json:"dir"`

	// Binds 는 호스트 디렉터리를 컨테이너 안에 그대로 보여 준다. (docker run -v /host:/container)
	Binds []Bind `json:"binds,omitempty"`

	// Net 이 nil 이면 네트워크 설정을 건드리지 않는다. (lo 만 올린다)
	Net *NetSpec `json:"net,omitempty"`
	// DNS 가 있으면 /etc/resolv.conf 를 이 네임서버들로 덮어쓴다.
	DNS []string `json:"dns,omitempty"`
	// HostNet 이면 네트워크 네임스페이스를 새로 만들지 않는다. (docker run --network host)
	HostNet bool `json:"hostNet,omitempty"`
}

// NetSpec 은 컨테이너 안에서 eth0 로 쓸 veth 한쪽 끝의 정보다.
type NetSpec struct {
	Peer    string `json:"peer"`    // 부모가 컨테이너 netns 로 밀어 넣은 veth 이름
	Address string `json:"address"` // "10.99.0.2/24"
	Gateway string `json:"gateway"` // "10.99.0.1"
}

// Bind 는 bind mount 하나다.
type Bind struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}
