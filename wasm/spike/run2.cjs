const nfs=require("fs"); const files=new Map([["/home/user/pod.yaml",new TextEncoder().encode("apiVersion: v1\nkind: Pod\nmetadata:\n  name: demo\nspec:\n  containers:\n  - name: c\n    image: nginx:1.29\n")]]);
globalThis.fs=require("./memfs.cjs")(files,()=>{}); globalThis.process={getuid:()=>1000,getgid:()=>1000,geteuid:()=>1000,getegid:()=>1000,getgroups:()=>[],pid:1,ppid:1,umask:()=>0,cwd:()=>"/home/user",chdir(){},exit:process.exit,stdout:process.stdout};
require("./wasm_exec.js");
(async()=>{let t=performance.now(); const go=new Go(); go.env={HOME:"/home/user",USER:"user",TZ:"UTC"}; const ready=new Promise(r=>globalThis.kubedrillReady=r);
const {instance}=await WebAssembly.instantiate(nfs.readFileSync(__dirname+"/kd.wasm"),go.importObject); go.run(instance); await ready; console.log("bereit nach",Math.round(performance.now()-t),"ms");
const run=l=>new Promise(r=>{const s=performance.now();kubedrillRun(l.split(" ").slice(1),(c,o,e)=>r([c,o,e,Math.round(performance.now()-s)]))});
for(const l of (nfs.readFileSync(__dirname+"/cmds.txt","utf8").trim()+"\nkubectl apply -f pod.yaml\nkubectl get pods\nkubectl diff -f pod.yaml\nkubectl config get-contexts").split("\n")){const [c,o,e,ms]=await run(l);console.log("$",l,"->",c,ms+"ms",(o+e).split("\n").length-1,"Zeilen |",(e||o).split("\n")[0].slice(0,100))}
console.log("Speicher MB",Math.round(instance.exports.mem.buffer.byteLength/1e6));nfs.fsyncSync;process.exit?.(0)})()
